#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

# The implicit access holds the cluster's key, not a principal of its
# own: the block shows on the Buckety itself.
wait_ready buckety/sticky-orig 120s
wait_ready bucketyaccess/sticky-orig 120s

# Body in test/e2e/lib.sh: controller behaviour, identical for every driver.
backend_stickiness_scenario site-mail "$(dirname "$0")/renamed.yaml"
