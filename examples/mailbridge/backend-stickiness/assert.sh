#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

# The implicit access holds an account at the bridge, a revocable
# principal: while the backend is missing, it is the access's revoke
# that blocks the deletion.
wait_ready buckety/sticky-orig 120s
wait_ready bucketyaccess/sticky-orig 120s
[[ -n "$(mailbridge_account "$E2E_NAMESPACE/sticky-orig")" ]] || fail "no account for the implicit access"

# Body in test/e2e/lib.sh: controller behaviour, identical for every driver.
backend_stickiness_scenario site-mail "$(dirname "$0")/renamed.yaml"

# The account went with the access once its backend was back.
[[ -z "$(mailbridge_account "$E2E_NAMESPACE/sticky-orig")" ]] \
  || fail "account $E2E_NAMESPACE/sticky-orig survived its access"
