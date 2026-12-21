#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"
here="$(cd "$(dirname "$0")" && pwd)"

realm="${E2E_NAMESPACE}-shared"
wait_ready buckety/shared 120s
for s in shared-openid shared-openid-again shared-proxy; do
  wait_ready "bucketyaccess/$s" 120s
  secret_has_keys "$s" realm issuer clientId clientSecret
  [[ "$(condition_status "bucketyaccess/$s" ScopingNotImplemented)" == "True" ]] \
    || fail "$s: ScopingNotImplemented should be True, the secret is the client's"
done

# Two accesses naming one client get its one secret; another client
# has its own.
[[ "$(secret_value shared-openid clientId)" == "$realm-openid" ]] || fail "shared-openid clientId is '$(secret_value shared-openid clientId)'"
[[ "$(secret_value shared-proxy clientId)" == oauth2-proxy ]] || fail "shared-proxy clientId is '$(secret_value shared-proxy clientId)'"
[[ "$(secret_value shared-openid clientSecret)" == "$(secret_value shared-openid-again clientSecret)" ]] \
  || fail "two accesses to the same client carry different secrets"
[[ "$(secret_value shared-openid clientSecret)" != "$(secret_value shared-proxy clientSecret)" ]] \
  || fail "two clients carry the same secret"
[[ "$(kc get bucketyaccess/shared-openid-again -o jsonpath='{.status.principal}')" == "$realm/$realm-openid" ]] \
  || fail "shared-openid-again status.principal is not $realm/$realm-openid"

# A public client and a client no snippet defines are refused, with no
# Secret.
wait_ready_reason bucketyaccess/shared-spa GrantFailed 60
kc get bucketyaccess/shared-spa -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' | grep -q "not confidential" \
  || fail "shared-spa should say the client is not confidential"
wait_ready_reason bucketyaccess/shared-builtin GrantFailed 60
kc get bucketyaccess/shared-builtin -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' | grep -q "not defined by the Buckety's realm or feature snippets" \
  || fail "shared-builtin should say the snippets do not define the client"
for s in shared-spa shared-builtin; do
  if kc get "secret/$s" >/dev/null 2>&1; then
    fail "a Secret was minted for the refused access $s"
  fi
done

# Writer is refused at admission while the Buckety exists.
log "applying writer.yaml; expecting admission to refuse role Writer"
err="$(mktemp)"
trap 'rm -f "$err"' EXIT
if kc apply -f "$here/writer.yaml" 2>"$err"; then
  fail "admission accepted a Writer access"
fi
grep -q 'role "Writer" is not supported by keycloak' "$err" || fail "the refusal should name the role: $(cat "$err")"

kc wait --for=condition=Complete --timeout=180s job/shared-tokens \
  || { kc logs job/shared-tokens >&2 || true; fail "tokens Job did not complete"; }

# Deletion blocks on explicit accesses; removing them deletes the
# realm (retentionPolicy=Delete). Revoking a client-mode access
# changes nothing in Keycloak.
log "deleting buckety/shared; expecting BlockedByAccesses"
kc delete buckety/shared --wait=false
wait_condition buckety/shared BlockedByAccesses True 60s
[[ -n "$(keycloak_client_id "$realm" oauth2-proxy)" ]] || fail "deleting the Buckety changed the realm while accesses remain"
kc delete bucketyaccess --all --wait=true --timeout=90s
kc wait --for=delete buckety/shared --timeout=90s \
  || fail "shared deletion did not complete after the accesses were removed"
if keycloak_realm_exists "$realm"; then
  fail "realm $realm still present after retentionPolicy=Delete"
fi

log "multi-consumer PASS"
