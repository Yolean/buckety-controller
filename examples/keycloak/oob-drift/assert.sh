#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

# The e2e controller re-checks every 15s (--periodic-recheck), so
# every repair below is expected within a few re-checks. Secrets are
# compared in variables and never printed.

realm="${E2E_NAMESPACE}-drift"
wait_ready buckety/drift 120s
wait_ready bucketyaccess/drift-openid 120s
wait_ready bucketyaccess/drift-proxy 120s

# keycloak_secret <clientId>: the client's current secret in Keycloak.
keycloak_secret() {
  local id
  id="$(keycloak_client_id "$realm" "$1")"
  [[ -n "$id" ]] || return 1
  kc_admin get "clients/$id/client-secret" -r "$realm" --fields value --format csv --noquotes
}
# secret_matches <secret-name> <clientId>: the Secret carries the
# client's current secret.
secret_matches() {
  local want
  want="$(keycloak_secret "$2")" || return 1
  [[ -n "$want" && "$(secret_value "$1" clientSecret 2>/dev/null)" == "$want" ]]
}
secret_matches drift-openid "$realm-openid" || fail "Secret/drift-openid does not carry the client's secret"
secret_matches drift-proxy oauth2-proxy || fail "Secret/drift-proxy does not carry the client's secret"

# 1. A secret regenerated in Keycloak reaches the Secret.
before="$(secret_value drift-openid clientSecret)"
log "out-of-band: regenerating the secret of $realm-openid"
kc_admin create "clients/$(keycloak_client_id "$realm" "$realm-openid")/client-secret" -r "$realm" >/dev/null
regenerated() { [[ "$(secret_value drift-openid clientSecret)" != "$before" ]] && secret_matches drift-openid "$realm-openid"; }
wait_until 90 "the regenerated secret in Secret/drift-openid" regenerated

# 2. A secret written into the Secret is replaced by Keycloak's: the
# controller copies the client's secret, it does not set it.
log "writing a made-up clientSecret into Secret/drift-openid"
kc patch secret/drift-openid --type=merge -p '{"stringData":{"clientSecret":"not-the-clients-secret"}}' >/dev/null
wait_until 90 "Secret/drift-openid restored to the client's secret" secret_matches drift-openid "$realm-openid"

# 3. A deleted Secret is minted again, with the same secret.
log "deleting Secret/drift-openid"
kc delete secret/drift-openid
wait_until 90 "Secret/drift-openid minted again" secret_matches drift-openid "$realm-openid"

# 4. A feature's client deleted by a realm admin is imported again,
# with a new secret, which reaches its access's Secret.
before="$(secret_value drift-proxy clientSecret)"
log "out-of-band: deleting client oauth2-proxy"
kc_admin delete "clients/$(keycloak_client_id "$realm" oauth2-proxy)" -r "$realm"
proxy_back() { [[ -n "$(keycloak_client_id "$realm" oauth2-proxy)" ]]; }
wait_until 90 "client oauth2-proxy imported again" proxy_back
wait_event buckety/drift FeatureImported 60
new_proxy_secret() { [[ "$(secret_value drift-proxy clientSecret)" != "$before" ]] && secret_matches drift-proxy oauth2-proxy; }
wait_until 90 "the new client's secret in Secret/drift-proxy" new_proxy_secret

# 5. A realm setting changed by a realm admin is reported, never
# reverted: SnippetDrift, with Ready unaffected.
log "out-of-band: changing the realm's displayName"
kc_admin update "realms/$realm" -s 'displayName=Changed by an admin'
wait_condition buckety/drift SnippetDrift True 90s
kc get buckety/drift -o jsonpath='{.status.conditions[?(@.type=="SnippetDrift")].message}' | grep -q displayName \
  || fail "SnippetDrift should name displayName"
[[ "$(condition_status buckety/drift Ready)" == "True" ]] || fail "SnippetDrift must not take the realm out of Ready"
[[ "$(kc_admin get "realms/$realm" --fields displayName --format csv --noquotes)" == "Changed by an admin" ]] \
  || fail "the controller reverted the admin's displayName"
log "out-of-band: restoring the displayName"
kc_admin update "realms/$realm" -s "displayName=Realm $realm"
snippet_drift_cleared() { [[ -z "$(condition_status buckety/drift SnippetDrift)" ]]; }
wait_until 90 "SnippetDrift cleared" snippet_drift_cleared

# 6. A realm deleted out of band is created again from the snippets,
# features included, and the accesses carry the new clients' secrets.
before="$(secret_value drift-openid clientSecret)"
log "out-of-band: deleting realm $realm"
kc_admin delete "realms/$realm"
realm_back() { keycloak_realm_exists "$realm" && proxy_back; }
wait_until 120 "realm $realm created again with its feature" realm_back
new_openid_secret() { [[ "$(secret_value drift-openid clientSecret)" != "$before" ]] && secret_matches drift-openid "$realm-openid"; }
wait_until 90 "the recreated client's secret in Secret/drift-openid" new_openid_secret
wait_until 90 "Secret/drift-proxy follows the recreated realm" secret_matches drift-proxy oauth2-proxy
wait_ready buckety/drift 60s
wait_ready bucketyaccess/drift-openid 60s

log "oob-drift PASS"
