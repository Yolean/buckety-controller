#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

: "${E2E_ORIGINAL_CONFIG:?harness must set E2E_ORIGINAL_CONFIG}"
accesses=(newsletter-app newsletter-worker)

# expect_slot <slot> [timeoutSeconds]
# Waits until every access's Secret carries the slot's key and the
# slot annotation, and its status.principal is keys.<slot>.
expect_slot() {
  local slot="$1" timeout="${2:-120}" want a
  want="$(secret_sha256 "sendgrid-key-$slot" apiKey "$E2E_CONTROLLER_NS")"
  log "waiting for every access Secret to carry slot $slot (timeout ${timeout}s)"
  local deadline=$(( $(date +%s) + timeout ))
  for a in "${accesses[@]}"; do
    until [[ "$(secret_sha256 "$a" apiKey)" == "$want" \
          && "$(secret_annotation "$a" buckety.yolean.se/key-slot)" == "$slot" \
          && "$(kc get "bucketyaccess/$a" -o jsonpath='{.status.principal}')" == "keys.$slot" ]]; do
      (( $(date +%s) < deadline )) || fail "Secret/$a does not carry slot $slot: annotation '$(secret_annotation "$a" buckety.yolean.se/key-slot)', principal '$(kc get "bucketyaccess/$a" -o jsonpath='{.status.principal}')'"
      sleep 3
    done
  done
}

wait_ready buckety/newsletter 120s
for a in "${accesses[@]}"; do
  wait_ready "bucketyaccess/$a" 120s
  secret_has_keys "$a" mailbox endpoint apiKey
done
expect_slot a 30
# Writer with the cluster's key, which is not scoped to the sender:
# the controller says so. ReadWrite gets no such condition.
[[ "$(condition_status bucketyaccess/newsletter-app ScopingNotImplemented)" == "True" ]] \
  || fail "ScopingNotImplemented should be True for Writer with the cluster's key"

# Rotation, first version: the new key is in the unused slot b
# already; the operator switches active and the controller restarts.
rotated="$(mktemp)"
sed 's/^    active: a$/    active: b/' "$E2E_ORIGINAL_CONFIG" >"$rotated"
grep -q '^    active: b$' "$rotated" || fail "could not derive a config with active: b from $E2E_ORIGINAL_CONFIG"
trap 'controller_config_restore; rm -f "$rotated"' EXIT
log "switching the active key slot to b"
controller_config_apply "$rotated"

expect_slot b 120
for a in "${accesses[@]}"; do
  wait_ready "bucketyaccess/$a" 30s
  # The reconciler reports a replaced credential, which tells the
  # operator to restart workloads that read the key once.
  wait_event "bucketyaccess/$a" PrincipalReplaced 60
  [[ "$(secret_value "$a" endpoint)" == "https://api.eu.sendgrid.com" ]] || fail "endpoint changed on rotation"
done

# And back, as the next rotation would go.
trap - EXIT
controller_config_restore
rm -f "$rotated"
expect_slot a 120

log "key-rotation PASS"
