#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"
here="$(cd "$(dirname "$0")" && pwd)"

# The harness's config sets the backend's defaults.zone; 'e2e' unless
# overridden.
zone="${E2E_BACKEND_ZONE:-e2e}"
realm="${E2E_NAMESPACE}-${zone}-templated-v003"

wait_ready buckety/templated 120s
resolved="$(kc get buckety/templated -o jsonpath='{.status.backendResourceName}')"
[[ "$resolved" == "$realm" ]] || fail "backendResourceName='$resolved', expected '$realm'"
keycloak_realm_exists "$realm" || fail "realm $realm does not exist"

# Snippets and the access's clientId see the resolved name.
wait_ready bucketyaccess/templated-openid 120s
[[ "$(secret_value templated-openid clientId)" == "$realm-openid" ]] \
  || fail "clientId is '$(secret_value templated-openid clientId)', expected '$realm-openid'"
[[ "$(kc_admin get "realms/$realm" --fields displayName --format csv --noquotes)" == "Realm $realm" ]] \
  || fail "the base snippet's displayName did not render \${name} as the realm name"

# Stickiness: a label change does not change the resolved name.
log "patching label yolean.se/generation -> 042"
kc patch buckety/templated --type=merge -p '{"metadata":{"labels":{"yolean.se/generation":"042"}}}'
sleep 5
resolved="$(kc get buckety/templated -o jsonpath='{.status.backendResourceName}')"
[[ "$resolved" == "$realm" ]] \
  || fail "backendResourceName changed to '$resolved' after the label patch; it must be sticky"
wait_ready buckety/templated 30s
if keycloak_realm_exists "${E2E_NAMESPACE}-${zone}-templated-v042"; then
  fail "a realm was made for the patched label"
fi

err="$(mktemp)"
trap 'rm -f "$err"' EXIT
# expect_refused <file> <regex> <what>
expect_refused() {
  log "applying $(basename "$1"); expecting admission to refuse $3"
  if kc apply -f "$1" 2>"$err"; then
    fail "admission accepted $3"
  fi
  grep -qE "$2" "$err" || fail "the refusal of $3 should match /$2/: $(cat "$err")"
}
expect_refused "$here/bad-template.yaml" "no.such/label" "a template referencing a missing label"
expect_refused "$here/bad-name.yaml" "realm name .* must be letters, digits" "a name that is no realm name"
expect_refused "$here/bad-prefix.yaml" "does not start with a prefix" "a name outside allowedNamePrefixes"

log "naming-templates PASS"
