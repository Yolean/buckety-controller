#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

wait_ready buckety/site-mail 120s
wait_ready bucketyaccess/site-mail 120s
secret_has_keys site-mail mailbox endpoint apiKey
secret_owned_label site-mail

[[ "$(secret_value site-mail mailbox)" == "site-mail@example.com" ]] \
  || fail "mailbox is '$(secret_value site-mail mailbox)'"
# The region's API host, from the backend's region: eu.
[[ "$(secret_value site-mail endpoint)" == "https://api.eu.sendgrid.com" ]] \
  || fail "endpoint is '$(secret_value site-mail endpoint)'"
# The active slot's key (a), compared by hash.
[[ "$(secret_sha256 site-mail apiKey)" == "$(secret_sha256 sendgrid-key-a apiKey "$E2E_CONTROLLER_NS")" ]] \
  || fail "apiKey is not the key of slot a"
if kc get secret site-mail -o json | jq -e '.data | has("ca.crt")' >/dev/null; then
  fail "ca.crt in a Secret for SendGrid's public endpoint"
fi
# The slot, never the key, on the Secret and the access.
[[ "$(secret_annotation site-mail buckety.yolean.se/key-slot)" == "a" ]] \
  || fail "Secret annotation buckety.yolean.se/key-slot is '$(secret_annotation site-mail buckety.yolean.se/key-slot)'"
[[ "$(kc get bucketyaccess/site-mail -o jsonpath='{.status.principal}')" == "keys.a" ]] \
  || fail "status.principal is '$(kc get bucketyaccess/site-mail -o jsonpath='{.status.principal}')'"
# The implicit access is ReadWrite: no ScopingNotImplemented, though
# the key is the cluster's (Scoped=false).
[[ -z "$(condition_status bucketyaccess/site-mail ScopingNotImplemented)" ]] \
  || fail "ScopingNotImplemented on a ReadWrite access"

# Reader is refused: mail is send-only.
if out="$(kc apply -f - 2>&1 <<'EOF'
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: site-mail-reader
spec:
  bucketyRef:
    name: site-mail
  credentialsSecretName: site-mail-reader
  role: Reader
EOF
)"; then
  fail "a Reader access was admitted: $out"
fi
grep -q "send-only" <<<"$out" || fail "the Reader refusal does not say why: $out"

log "happy-path PASS"
