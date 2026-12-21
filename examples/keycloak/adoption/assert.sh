#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"
here="$(cd "$(dirname "$0")" && pwd)"

fresh="${E2E_NAMESPACE}-adopt-fresh"
pre="${E2E_NAMESPACE}-adopt-pre"
void="${E2E_NAMESPACE}-adopt-void"
ungranted="${E2E_NAMESPACE}-adopt-ungranted"

has_user() {
  kc_admin get users -r "$1" -q "username=$2" -q exact=true --fields username --format csv --noquotes | grep -qx "$2"
}

kc apply -f "$here/fresh.yaml"
wait_ready buckety/adopt-fresh 120s
assert_provenance adopt-fresh Created

# Realms made by someone else, as earlier scripts made them: one with
# a user, two empty. The platform grants the controller the roles of
# two of them, as Keycloak grants a realm's creator.
log "pre-creating $pre (with a user), $void and $ungranted (empty)"
for r in "$pre" "$void" "$ungranted"; do
  kc_admin create realms -s "realm=$r" -s enabled=true >/dev/null || fail "cannot create realm $r"
done
kc_admin create users -r "$pre" -s username=predates-the-cr -s enabled=true >/dev/null \
  || fail "cannot create a user in $pre"
keycloak_grant_controller "$pre"
keycloak_grant_controller "$void"

# Not empty: refused, nothing stamped, no Secret.
kc apply -f "$here/pre.yaml"
wait_ready_reason buckety/adopt-pre BackendResourceExists 60
[[ -z "$(kc get buckety/adopt-pre -o jsonpath='{.status.provenance}')" ]] \
  || fail "adopt-pre was stamped while adoption was refused"
if kc get secret/adopt-pre-proxy >/dev/null 2>&1; then
  fail "Secret minted while adoption was refused"
fi
[[ -z "$(keycloak_client_id "$pre" oauth2-proxy)" ]] || fail "a feature was imported into a realm whose adoption was refused"

# Empty: adopted under the default policy.
kc apply -f "$here/void.yaml"
wait_ready buckety/adopt-void 120s
assert_provenance adopt-void Adopted

# Empty but unreadable to the controller: refused like a realm with
# content.
kc apply -f "$here/ungranted.yaml"
wait_ready_reason buckety/adopt-ungranted BackendResourceExists 60
kc delete buckety/adopt-ungranted --wait=true --timeout=60s

# Explicit opt-in claims the realm: its user stays, the missing
# feature is imported, its client's secret reaches the access, and
# the realm's differences from the realm snippets are reported.
log "unblocking adopt-pre with spec.adoption=Adopt"
kc patch buckety/adopt-pre --type=merge -p '{"spec":{"adoption":"Adopt"}}'
wait_ready buckety/adopt-pre 120s
assert_provenance adopt-pre Adopted
has_user "$pre" predates-the-cr || fail "adopting $pre lost its user"
[[ -n "$(keycloak_client_id "$pre" oauth2-proxy)" ]] || fail "the feature was not imported into the adopted realm"
wait_event buckety/adopt-pre FeatureImported 60
wait_ready bucketyaccess/adopt-pre-proxy 120s
secret_has_keys adopt-pre-proxy realm issuer clientId clientSecret
wait_condition buckety/adopt-pre SnippetDrift True 60s
kc get buckety/adopt-pre -o jsonpath='{.status.conditions[?(@.type=="SnippetDrift")].message}' | grep -q passwordPolicy \
  || fail "SnippetDrift should name passwordPolicy, which the pre-created realm lacks"

# Deleting adopted Bucketies keeps their realms despite
# retentionPolicy=Delete.
log "deleting adopted Bucketies (retentionPolicy=Delete must degrade to Retain)"
kc delete bucketyaccess/adopt-pre-proxy --wait=true --timeout=60s
kc delete buckety/adopt-pre --wait=true --timeout=90s
kc delete buckety/adopt-void --wait=true --timeout=90s
keycloak_realm_exists "$pre" || fail "adopted realm $pre was deleted"
keycloak_realm_exists "$void" || fail "adopted realm $void was deleted"
has_user "$pre" predates-the-cr || fail "adopted realm $pre lost its user"

# Created realms still delete normally.
kc delete buckety/adopt-fresh --wait=true --timeout=90s
if keycloak_realm_exists "$fresh"; then
  fail "created realm $fresh survived retentionPolicy=Delete"
fi

log "cleaning up the pre-created realms out-of-band"
for r in "$pre" "$void" "$ungranted"; do
  kc_admin delete "realms/$r" || fail "cannot delete realm $r"
done

log "adoption PASS"
