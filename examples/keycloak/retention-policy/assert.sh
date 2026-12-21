#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

keep="$E2E_NAMESPACE-keep-me"
drop="$E2E_NAMESPACE-drop-me"

has_user() {
  kc_admin get users -r "$1" -q username=support-agent -q exact=true --fields username --format csv --noquotes \
    | grep -qx support-agent
}

wait_ready buckety/keep-me 120s
wait_ready buckety/drop-me 120s
for r in "$keep" "$drop"; do
  has_user "$r" || fail "realm $r lacks the feature's user support-agent"
done

# Retain: the realm survives its Buckety, with its users.
log "deleting Buckety/keep-me (Retain)"
kc delete buckety/keep-me --wait=true --timeout=90s
keycloak_realm_exists "$keep" || fail "retained realm $keep is gone"
has_user "$keep" || fail "retained realm $keep lost its user"

# Delete: the realm goes, with its users and clients.
log "deleting Buckety/drop-me (Delete)"
kc delete buckety/drop-me --wait=true --timeout=90s
if keycloak_realm_exists "$drop"; then
  fail "realm $drop still present after retentionPolicy=Delete"
fi

# The retained realm is this scenario's to clean up.
kc_admin delete "realms/$keep" || fail "cannot delete the retained realm $keep"

log "retention-policy PASS"
