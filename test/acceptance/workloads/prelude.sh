# Prepended to every workload script. The suite believes a workload
# only when its log has the marker line that ok, accepted or step_ok
# prints: exit code 0 with an empty log is a failure.
#
# MODE is what the workload is to do:
#   use            write and read back, once
#   reader         read, and be refused a write
#   loop           write and read back until stopped, a line per round
#   until-revoked  log in until the backend refuses the credential
set -eu
export HOME=/tmp
cd /tmp

ok() { echo "acceptance-ok: $*"; exit 0; }
fail() { echo "acceptance-failed: $*"; exit 1; }
accepted() { echo "acceptance-accepted: $*"; }
step_ok() { echo "step-ok: $*"; }
step_fail() { echo "step-failed: $*"; }

# until_revoked needs login, which tries the credential with a new
# connection and leaves the answer in /tmp/out, and denied, which
# tells a refused credential from any other failure. The credential
# must be accepted first: a backend that refuses everything proves no
# revocation.
until_revoked() {
  i=0
  while :; do
    if login; then break; fi
    i=$((i + 1))
    [ "$i" -lt "${ACCEPT_TRIES:-10}" ] || { tail -n 5 /tmp/out; fail "the credential was not accepted before the revocation"; }
    sleep 2
  done
  accepted "the credential works before the revocation"
  start="$(date +%s)"
  while :; do
    if login; then
      last="still accepted"
    elif denied; then
      ok "accepted before, refused $(($(date +%s) - start))s later"
    else
      last="neither accepted nor refused: $(tail -n 1 /tmp/out)"
    fi
    [ $(($(date +%s) - start)) -lt "${REVOKE_SECONDS:-60}" ] || fail "after ${REVOKE_SECONDS:-60}s: $last"
    sleep 1
  done
}
