#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

platform="$E2E_NAMESPACE"
ta="${platform}-ta"
tb="${platform}-tb"
tenant_label="e2e.buckety.yolean.se/tenant"

# Tenant namespaces, fresh: a failed earlier run leaves its own.
for n in "$ta" "$tb"; do
  if kcg get namespace "$n" >/dev/null 2>&1; then
    kcg delete namespace "$n" --wait=true --timeout=120s
  fi
  kcg create namespace "$n"
done
kcg label namespace "$ta" "${tenant_label}=true"

wait_ready buckety/events 120s
events_topic="$(kc get buckety/events -o jsonpath='{.status.backendResourceName}')"
[[ "$events_topic" == "${platform}.events" ]] \
  || fail "buckety/events resolved to '$events_topic', wanted '${platform}.events'"

# reader_access <namespace>: a Reader of the platform's events topic.
reader_access() {
  cat <<YAML
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: events-reader
  namespace: $1
spec:
  bucketyRef:
    name: events
    namespace: $platform
  credentialsSecretName: events-reader
  role: Reader
YAML
}

# 1. The labelled tenant reads the platform's topic.
reader_access "$ta" | kcg apply -f -
kcg -n "$ta" wait --for=condition=Ready bucketyaccess/events-reader --timeout=60s \
  || { kcg -n "$ta" get bucketyaccess/events-reader -o yaml >&2; fail "the labelled tenant's Reader is not Ready"; }
got="$(kcg -n "$ta" get secret/events-reader -o jsonpath='{.data.topic}' | base64 -d)"
[[ "$got" == "$events_topic" ]] || fail "the tenant's Secret names topic '$got', wanted '$events_topic'"

# 2. The unlabelled tenant is refused at admission.
if out="$(reader_access "$tb" | kcg apply -f - 2>&1)"; then
  fail "a Reader in the unlabelled namespace was admitted: $out"
fi
grep -q "does not share with namespace \"$tb\" as Reader" <<<"$out" \
  || fail "unexpected refusal: $out"

# 3. The selector access is Ready before any tenant opts in.
wait_ready bucketyaccess/user-states 60s
secret_has_keys user-states bootstrap
if [[ -n "$(kc get secret/user-states -o jsonpath='{.data.topic}')" ]]; then
  fail "the selector access's Secret has a topic key"
fi

# user_states <namespace> <shares:true|false>: a tenant's topic,
# labelled for the selector, shared with the platform as Writer when
# asked to.
user_states() {
  cat <<YAML
apiVersion: buckety.yolean.se/v1alpha1
kind: Buckety
metadata:
  name: user-states
  namespace: $1
  labels:
    e2e.buckety.yolean.se/grant: user-states
spec:
  backend: kafka
  name: \${namespace}.user-states
  parameters:
    partitions: "1"
  retentionPolicy: Delete
YAML
  if [[ "$2" == true ]]; then
    cat <<YAML
  sharedWith:
  - namespaceSelector:
      matchLabels:
        kubernetes.io/metadata.name: $platform
    roles: [Writer]
YAML
  else
    echo "  sharedWith: []"
  fi
}

grants() {
  kc get bucketyaccess/user-states -o jsonpath='{range .status.grants[*]}{.namespace}/{.name}={.resource}{" "}{end}'
}
excluded() {
  kc get bucketyaccess/user-states -o jsonpath='{range .status.excluded[*]}{.namespace}/{.name}={.reason}{" "}{end}'
}
grants_are() { [[ "$(grants)" == "$1" ]]; }
excluded_are() { [[ "$(excluded)" == "$1" ]]; }

# 4. One tenant shares, the other does not; then both do.
user_states "$ta" true | kcg apply -f -
user_states "$tb" false | kcg apply -f -
kcg -n "$ta" wait --for=condition=Ready buckety/user-states --timeout=120s
kcg -n "$tb" wait --for=condition=Ready buckety/user-states --timeout=120s
wait_until 60 "user-states granted only ${ta}'s topic" \
  grants_are "${ta}/user-states=${ta}.user-states "
wait_until 30 "${tb}'s topic excluded as NotShared" \
  excluded_are "${tb}/user-states=NotShared "
[[ "$(condition_status bucketyaccess/user-states Excluded)" == "True" ]] \
  || { kc get bucketyaccess/user-states -o yaml >&2; fail "Excluded is not True"; }
wait_ready bucketyaccess/user-states 30s

user_states "$tb" true | kcg apply -f -
wait_until 60 "user-states granted both tenants' topics" \
  grants_are "${ta}/user-states=${ta}.user-states ${tb}/user-states=${tb}.user-states "
wait_until 30 "nothing excluded" excluded_are ""
[[ "$(condition_status bucketyaccess/user-states Excluded)" == "False" ]] \
  || fail "Excluded is not False with every match granted"

# 5. The tenant namespace loses its label: its Reader is revoked and
# keeps its Secret; the label back, it is granted again.
reader_reason() {
  kcg -n "$ta" get bucketyaccess/events-reader -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'
}
reader_reason_is() { [[ "$(reader_reason)" == "$1" ]]; }
kcg label namespace "$ta" "${tenant_label}-"
wait_until 60 "the unlabelled tenant's Reader revoked (NotShared)" reader_reason_is NotShared
kcg -n "$ta" get secret/events-reader >/dev/null \
  || fail "the revoked Reader's Secret is gone; it is kept for the grant to resume"
kcg label namespace "$ta" "${tenant_label}=true"
wait_until 60 "the relabelled tenant's Reader granted again" reader_reason_is SecretMinted

# 6. A tenant withdraws its sharedWith.
user_states "$tb" false | kcg apply -f -
wait_until 60 "user-states no longer granted ${tb}'s topic" \
  grants_are "${ta}/user-states=${ta}.user-states "
wait_until 30 "${tb}'s topic excluded again" excluded_are "${tb}/user-states=NotShared "

# 7. The tenant's access blocks the platform's Buckety deletion.
kc delete buckety/events --wait=false
wait_condition buckety/events BlockedByAccesses True 60s
msg="$(kc get buckety/events -o jsonpath='{.status.conditions[?(@.type=="BlockedByAccesses")].message}')"
[[ "$msg" == *"${ta}/events-reader"* ]] || fail "BlockedByAccesses does not name ${ta}/events-reader: $msg"
kcg -n "$ta" delete bucketyaccess/events-reader --wait=true --timeout=60s
kc wait --for=delete buckety/events --timeout=60s \
  || fail "buckety/events not deleted after the tenant's access was"

# Cleanup: the selector access first, so that the tenants' Bucketies
# (retentionPolicy Delete) go without a grant pointing at them.
kc delete bucketyaccess/user-states --wait=true --timeout=60s
for n in "$ta" "$tb"; do
  kcg -n "$n" delete buckety/user-states --wait=true --timeout=120s
  kcg delete namespace "$n" --wait=false
done

log "shared-with PASS"
