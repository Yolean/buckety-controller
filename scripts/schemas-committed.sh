#!/usr/bin/env bash
#
# Fails unless schema/ in the work tree is what git has, after
# go run ./scripts/gen-cr-schemas rewrote it:
#
#   scripts/schemas-committed.sh
#
# - no changes to tracked files: git diff --exit-code, which compares with
#   the index, so a change already staged passes;
# - no untracked files, which git diff does not see: git ls-files
#   --others, which status.showUntrackedFiles does not hide. Files that
#   .gitignore excludes pass.
#
# A failing git fails the script. The task checks and CI's e2e job run it.

set -euo pipefail

here() { cd "$(dirname "${BASH_SOURCE[0]}")" && pwd; }
cd "$(here)/.."

git diff --exit-code -- schema/
untracked=$(git ls-files --others --exclude-standard -- schema/)
if [[ -n "$untracked" ]]; then
  echo "untracked files under schema/, which gen-cr-schemas wrote:" >&2
  echo "$untracked" >&2
  exit 1
fi
