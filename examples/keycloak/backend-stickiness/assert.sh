#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

# Body in test/e2e/lib.sh: controller behaviour, identical for every driver.
backend_stickiness_scenario keycloak "$(dirname "$0")/renamed.yaml"

# The realm went with sticky-orig once its backend was back.
if keycloak_realm_exists "$E2E_NAMESPACE-sticky-orig"; then
  fail "realm $E2E_NAMESPACE-sticky-orig survived its Buckety (retentionPolicy=Delete)"
fi
