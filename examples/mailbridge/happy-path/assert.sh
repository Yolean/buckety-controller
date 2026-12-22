#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

id="$E2E_NAMESPACE/site-mail"
wait_ready buckety/site-mail 120s
wait_ready bucketyaccess/site-mail 120s
secret_has_keys site-mail mailbox endpoint apiKey ca.crt
secret_owned_label site-mail

mailbox="$(secret_value site-mail mailbox)"
[[ "$mailbox" == "site-mail@example.com" ]] || fail "mailbox is '$mailbox'"
[[ "$(kc get buckety/site-mail -o jsonpath='{.status.backendResourceName}')" == "site-mail" ]] \
  || fail "status.backendResourceName is not the local part site-mail"
[[ "$(secret_value site-mail endpoint)" == "https://mailbridge.mail.svc.cluster.local" ]] \
  || fail "endpoint is '$(secret_value site-mail endpoint)'"
[[ "$(secret_sha256 site-mail ca.crt)" == "$(secret_sha256 mail-ca ca.crt mail)" ]] \
  || fail "ca.crt is not the CA of caSecretRef"
[[ "$(kc get bucketyaccess/site-mail -o jsonpath='{.status.principal}')" == "$id" ]] \
  || fail "status.principal is '$(kc get bucketyaccess/site-mail -o jsonpath='{.status.principal}')', expected $id"
# A key of its own, that sends only as the Buckety's sender: scoped.
[[ -z "$(condition_status bucketyaccess/site-mail ScopingNotImplemented)" ]] \
  || fail "ScopingNotImplemented set on a scoped access"

# Grant wrote the key's hash and the sender into the accounts Secret.
entry="$(mailbridge_account "$id")"
[[ -n "$entry" ]] || fail "no account $id in mail/mailbridge-accounts"
jq -e --arg h "$(secret_sha256 site-mail apiKey)" --arg m "$mailbox" \
  '.sha256 == $h and .senders == [$m]' <<<"$entry" >/dev/null \
  || fail "account $id does not hold the key's hash and the sender $mailbox"

# A send through the published mailbridge image with that key is
# accepted and delivered; another from address is refused.
kc wait --for=condition=Complete --timeout=300s job/site-mail-send \
  || { kc logs job/site-mail-send >&2 || true; fail "send Job did not complete"; }
kc logs job/site-mail-send >&2 || true

# Revoke: keep a copy of the key, delete the access, and the entry
# goes; the bridge then refuses the key.
kc get secret site-mail -o json \
  | jq '{apiVersion, kind, type, data, metadata: {name: "site-mail-revoked"}}' \
  | kc create -f - >/dev/null
kc delete bucketyaccess/site-mail --wait=true --timeout=90s
deadline=$(( $(date +%s) + 60 ))
while [[ -n "$(mailbridge_account "$id")" ]]; do
  (( $(date +%s) < deadline )) || fail "account $id still in the accounts Secret 60s after its access was deleted"
  sleep 2
done
log "account $id removed from the accounts Secret"
kc apply -f "$(dirname "$0")/revoked-job.yaml"
kc wait --for=condition=Complete --timeout=300s job/site-mail-revoked \
  || { kc logs job/site-mail-revoked >&2 || true; fail "the revoked key was not refused"; }
kc logs job/site-mail-revoked >&2 || true

log "happy-path PASS"
