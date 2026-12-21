#!/usr/bin/env bash
set -euo pipefail
. "${E2E_LIB:-$(cd "$(dirname "$0")/../../../test/e2e" && pwd)}/lib.sh"

# The Secret comes from an explicit access, not defaultAccess: it is
# minted once the access is Ready, which the shared body does not wait
# for.
wait_ready bucketyaccess/dial-tone-openid 120s

# Body in test/e2e/lib.sh: controller behaviour, identical for every driver.
scaled_to_zero_scenario dial-tone dial-tone-openid "$(dirname "$0")/consumer-job.yaml" dial-tone-token realm issuer clientId clientSecret
