#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

realm="${E2E_NAMESPACE}-shape"
policy() { kc_admin get "realms/$realm" --fields passwordPolicy --format csv --noquotes; }
has_user() {
  kc_admin get users -r "$realm" -q "username=$1" -q exact=true --fields username --format csv --noquotes | grep -qx "$1"
}
ready_reason() { kc get buckety/shape -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'; }

wait_ready buckety/shape 120s
[[ "$(policy)" == "length(12) and digits(1) and notUsername" ]] || fail "passwordPolicy is '$(policy)' at creation"
[[ -z "$(condition_status buckety/shape SnippetDrift)" ]] || fail "SnippetDrift set on a realm just made from its snippets"

out="$(mktemp)"
trap 'rm -f "$out"' EXIT

# A mutable parameter, reconciled: a feature added to an existing
# realm is imported, and reported as a change.
log "adding feature 90-support-user.json"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"features":"20-oauth2-proxy.json,90-support-user.json"}}}'
wait_until 90 "user support-agent imported into $realm" has_user support-agent
wait_event buckety/shape FeatureImported 60

# A declared parameter changed after creation: accepted with a
# warning, not applied to the realm, reported as SnippetDrift while
# Ready stays True.
log "changing passwordMinLength to 16"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"passwordMinLength":"16"}}}' 2>"$out"
grep -q "parameters passwordMinLength changed: an existing realm keeps what its snippets made at creation" "$out" \
  || fail "no admission warning for a changed declared parameter: $(cat "$out")"
wait_condition buckety/shape SnippetDrift True 90s
kc get buckety/shape -o jsonpath='{.status.conditions[?(@.type=="SnippetDrift")].message}' | grep -q passwordPolicy \
  || fail "SnippetDrift should name passwordPolicy"
[[ "$(condition_status buckety/shape Ready)" == "True" ]] || fail "SnippetDrift must not take the realm out of Ready"
[[ "$(policy)" == "length(12) and digits(1) and notUsername" ]] || fail "the controller changed passwordPolicy to '$(policy)'"
wait_event buckety/shape SnippetDrift 60
log "changing passwordMinLength back to 12"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"passwordMinLength":"12"}}}'
snippet_drift_cleared() { [[ -z "$(condition_status buckety/shape SnippetDrift)" ]]; }
wait_until 90 "SnippetDrift cleared" snippet_drift_cleared

# Removing a feature removes nothing from the realm, and says so.
log "removing feature 90-support-user.json"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"features":"20-oauth2-proxy.json"}}}' 2>"$out"
grep -q "no longer lists 90-support-user.json: removing a feature removes nothing from the realm" "$out" \
  || fail "no admission warning for a removed feature: $(cat "$out")"
sleep 5
has_user support-agent || fail "removing the feature removed its user"

# A snippet key the ConfigMap lacks: admission does not read the
# ConfigMap, the reconciler reports SnippetError, and fixing the list
# recovers.
log "listing a feature the ConfigMap lacks"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"features":"20-oauth2-proxy.json,99-missing.json"}}}'
wait_ready_reason buckety/shape SnippetError 60
kc get buckety/shape -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' | grep -q "realm-snippets/99-missing.json: no such key" \
  || fail "SnippetError should name the ConfigMap and the key"
kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"features":"20-oauth2-proxy.json"}}}'
wait_ready buckety/shape 90s
[[ "$(ready_reason)" != SnippetError ]] || fail "still SnippetError"

# Refused at admission: values their declaration refuses, unknown
# keys, malformed snippet lists, bad access parameters.
# expect_refused <what> <regex> <kubectl args...>
expect_refused() {
  local what="$1" regex="$2"; shift 2
  log "expecting admission to refuse: $what"
  if "$@" 2>"$out"; then
    fail "admission accepted $what"
  fi
  grep -qE "$regex" "$out" || fail "the refusal of $what should match /$regex/: $(cat "$out")"
}
expect_refused "passwordMinLength below its minimum" "passwordMinLength: 4 is below the minimum 8" \
  kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"passwordMinLength":"4"}}}'
expect_refused "a non-integer passwordMinLength" "passwordMinLength" \
  kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"passwordMinLength":"12.5"}}}'
expect_refused "a redirectUris item outside its pattern" "redirectUris" \
  kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"redirectUris":"http://shop.example.com/*"}}}'
expect_refused "an undeclared parameter" 'unknown parameter "theme"' \
  kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"theme":"dark"}}}'
expect_refused "a feature listed twice" "lists \"20-oauth2-proxy.json\" twice" \
  kc patch buckety/shape --type=merge -p '{"spec":{"parameters":{"features":"20-oauth2-proxy.json,20-oauth2-proxy.json"}}}'
expect_refused "an access without clientId" "parameters.clientId is required" kc apply -f - <<'YAML'
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: shape-noclient
spec:
  bucketyRef:
    name: shape
  credentialsSecretName: shape-noclient
  role: Reader
YAML
expect_refused "an unknown access parameter" "unknown access parameter scope" kc apply -f - <<'YAML'
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: shape-scope
spec:
  bucketyRef:
    name: shape
  credentialsSecretName: shape-scope
  role: Reader
  parameters:
    clientId: ${name}-openid
    scope: admin
YAML

# An access admitted before its Buckety is checked by the reconciler:
# ReadWrite is refused with reason InvalidParameters and no Secret.
kc apply -f - <<'YAML'
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: later-rw
spec:
  bucketyRef:
    name: later
  credentialsSecretName: later-rw
  role: ReadWrite
  parameters:
    clientId: ${name}-openid
YAML
kc apply -f - <<'YAML'
apiVersion: buckety.yolean.se/v1alpha1
kind: Buckety
metadata:
  name: later
spec:
  backend: keycloak
  name: ${namespace}-${name}
  retentionPolicy: Delete
YAML
wait_ready buckety/later 120s
wait_ready_reason bucketyaccess/later-rw InvalidParameters 60
if kc get secret/later-rw >/dev/null 2>&1; then
  fail "a Secret was minted for a ReadWrite access"
fi
kc delete bucketyaccess/later-rw --wait=true --timeout=60s
kc delete buckety/later --wait=true --timeout=60s

# Nothing the refused updates named reached the realm.
[[ "$(policy)" == "length(12) and digits(1) and notUsername" ]] || fail "passwordPolicy changed to '$(policy)'"
wait_ready buckety/shape 30s

log "parameter-mutation PASS"
