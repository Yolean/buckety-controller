#!/usr/bin/env bash
#
# The release image as CI's e2e job builds it, then pushed if asked:
#
#   [IMAGE=<ref>] scripts/contain.sh
#
# scripts/build-image.sh builds the OCI layout into target/oci with the
# tag of the release pin (deploy/kustomize/release/kustomization.yaml),
# and the digest must be the pinned one, as CI asserts. With IMAGE set,
# crane pushes that layout there, as CI's publish job pushes it to
# ghcr.io; the digest is the pin's whatever the reference.
#
# The Go is go.mod's toolchain line, which CI installs (setup-go
# go-version-file): the digest is a function of the compiler, and the
# go command would otherwise build with a newer local Go.
#
# turbo runs this as the task contain (turbo.json).

set -euo pipefail

here() { cd "$(dirname "${BASH_SOURCE[0]}")" && pwd; }
cd "$(here)/.."

for c in go yq jq contain; do
  command -v "$c" >/dev/null || { echo "$c not on PATH" >&2; exit 1; }
done
if [[ -n "${IMAGE:-}" ]]; then
  command -v crane >/dev/null || { echo "crane not on PATH, and IMAGE is set" >&2; exit 1; }
fi

K=deploy/kustomize/release/kustomization.yaml
NAME=ghcr.io/yolean/buckety-controller
T=$(yq ".images[] | select(.name == \"$NAME\") | .newTag" "$K")
PINNED=$(yq ".images[] | select(.name == \"$NAME\") | .digest" "$K")
[[ -n "$T" && "$T" != null ]] || { echo "$K: no newTag" >&2; exit 1; }
[[ "$PINNED" == sha256:* ]] || { echo "$K: bad digest $PINNED" >&2; exit 1; }

GOTOOLCHAIN="$(go mod edit -json | jq -r '.Toolchain // empty')"
[[ -n "$GOTOOLCHAIN" ]] || { echo "go.mod has no toolchain line" >&2; exit 1; }
export GOTOOLCHAIN

BUILT=$(scripts/build-image.sh "$T" target/oci)
if [[ "$BUILT" != "$PINNED" ]]; then
  echo "Pinned digest in $K" >&2
  echo "  ${PINNED}" >&2
  echo "does not match the digest produced by this build with ${GOTOOLCHAIN}:" >&2
  echo "  ${BUILT}" >&2
  echo "Re-run scripts/bump-release.sh and commit the result." >&2
  exit 1
fi
echo "target/oci reproduces the pin ${NAME}:${T}@${PINNED}"

if [[ -n "${IMAGE:-}" ]]; then
  crane push target/oci "$IMAGE"
fi
