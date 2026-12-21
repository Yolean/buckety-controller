#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

dir="$(dirname "$0")"
mailbox=noreply@example.com

wait_ready buckety/site-a 120s
wait_ready bucketyaccess/site-a 120s
[[ "$(kc get buckety/site-a -o jsonpath='{.status.provenance}')" == Created ]] \
  || fail "site-a is not provenance Created"
[[ "$(secret_value site-a mailbox)" == "$mailbox" ]] || fail "site-a's mailbox is not $mailbox"
[[ -n "$(mailbridge_account "$E2E_NAMESPACE/site-a")" ]] || fail "no account for site-a"

# A second Buckety on the address: refused by default, since an
# account lists the sender already.
log "applying site-b on the same address, without adoption: Adopt"
kc apply -f "$dir/site-b.yaml"
wait_condition buckety/site-b Ready False 90s
[[ "$(kc get buckety/site-b -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}')" == BackendResourceExists ]] \
  || fail "site-b without Adopt is not BackendResourceExists"

log "setting adoption: Adopt on site-b"
kc patch buckety/site-b --type merge -p '{"spec":{"adoption":"Adopt"}}'
wait_ready buckety/site-b 120s
wait_ready bucketyaccess/site-b 120s
[[ "$(kc get buckety/site-b -o jsonpath='{.status.provenance}')" == Adopted ]] \
  || fail "site-b is not provenance Adopted"
[[ "$(secret_value site-b mailbox)" == "$mailbox" ]] || fail "site-b's mailbox is not $mailbox"
for a in site-a site-b; do
  [[ "$(mailbridge_account "$E2E_NAMESPACE/$a" | jq -c .senders)" == "[\"$mailbox\"]" ]] \
    || fail "the account of $a does not list exactly $mailbox"
done
[[ "$(secret_sha256 site-a apiKey)" != "$(secret_sha256 site-b apiKey)" ]] \
  || fail "site-a and site-b got the same key"

kc apply -f "$dir/both-send-job.yaml"
kc wait --for=condition=Complete --timeout=240s job/both-send \
  || { kc logs job/both-send --all-containers >&2 || true; fail "site-a and site-b did not both send from $mailbox"; }
kc logs job/both-send --all-containers | grep ': send as'

# Delete the Buckety that created the address (provenance Created,
# retentionPolicy Delete: the one whose deletion runs DeleteBuckety).
kc get secret site-a -o json \
  | jq '{apiVersion, kind, type, data, metadata: {name: "site-a-revoked"}}' \
  | kc apply -f - >/dev/null
log "deleting buckety/site-a"
kc delete buckety/site-a --timeout=120s
# The Buckety goes only after its implicit access is revoked.
[[ -z "$(mailbridge_account "$E2E_NAMESPACE/site-a")" ]] \
  || fail "site-a's account survived its Buckety"
[[ "$(mailbridge_account "$E2E_NAMESPACE/site-b" | jq -c .senders)" == "[\"$mailbox\"]" ]] \
  || fail "site-b's account changed when site-a was deleted"
[[ "$(condition_status buckety/site-b Ready)" == True ]] || fail "site-b not Ready after site-a's deletion"

# Both keys were loaded, so once the bridge refuses site-a's key it
# has reloaded the file without site-a's account; only then does
# site-b's send show that its account survived in the bridge too.
kc apply -f "$dir/site-a-revoked-job.yaml"
kc wait --for=condition=Complete --timeout=240s job/site-a-revoked \
  || { kc logs job/site-a-revoked >&2 || true; fail "site-a's key was not refused after its Buckety was deleted"; }
kc logs job/site-a-revoked | tail -1
kc apply -f "$dir/site-b-send-job.yaml"
kc wait --for=condition=Complete --timeout=120s job/site-b-send \
  || { kc logs job/site-b-send >&2 || true; fail "site-b could not send after site-a was deleted"; }
kc logs job/site-b-send

log "shared-sender PASS"
