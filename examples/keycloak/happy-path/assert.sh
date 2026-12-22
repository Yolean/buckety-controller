#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

realm="${E2E_NAMESPACE}-shop"
wait_ready buckety/shop 120s
wait_ready bucketyaccess/shop-openid 120s
secret_has_keys shop-openid realm issuer clientId clientSecret
secret_owned_label shop-openid

[[ "$(secret_value shop-openid realm)" == "$realm" ]] || fail "Secret realm is '$(secret_value shop-openid realm)', expected '$realm'"
[[ "$(kc get buckety/shop -o jsonpath='{.status.backendResourceName}')" == "$realm" ]] || fail "status.backendResourceName is not $realm"
[[ "$(secret_value shop-openid clientId)" == "$realm-openid" ]] || fail "clientId is '$(secret_value shop-openid clientId)'"
issuer="$(secret_value shop-openid issuer)"
[[ "$issuer" == "http://keycloak.keycloak.svc.cluster.local:8080/realms/$realm" ]] || fail "issuer is '$issuer'"
[[ "$(kc get bucketyaccess/shop-openid -o jsonpath='{.status.principal}')" == "$realm/$realm-openid" ]] \
  || fail "status.principal is '$(kc get bucketyaccess/shop-openid -o jsonpath='{.status.principal}')'"
if kc get secret shop-openid -o jsonpath='{.data}' | grep -q 'ca.crt'; then
  fail "ca.crt without caSecret"
fi

# The client's secret is shared by every access that names it, and is
# not this access's own: the controller says so.
[[ "$(condition_status bucketyaccess/shop-openid ScopingNotImplemented)" == "True" ]] \
  || fail "ScopingNotImplemented should be True for a client secret shared by every access"

# The realm has what its realm and feature snippets define.
keycloak_realm_exists "$realm" || fail "realm $realm does not exist"
[[ -n "$(keycloak_client_id "$realm" oauth2-proxy)" ]] || fail "feature 20-oauth2-proxy.json not imported"
kc_admin get users -r "$realm" -q username=support-agent -q exact=true --fields username --format csv --noquotes \
  | grep -qx support-agent || fail "feature 90-support-user.json not imported"
[[ "$(kc_admin get "realms/$realm" --fields passwordPolicy --format csv --noquotes)" == "length(12) and digits(1) and notUsername" ]] \
  || fail "passwordPolicy not rendered from the backend default"

kc wait --for=condition=Complete --timeout=180s job/shop-token \
  || { kc logs job/shop-token >&2 || true; fail "token Job did not complete"; }

log "happy-path PASS"
