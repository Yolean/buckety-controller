# GCS workload against an emulator, which has the JSON API over plain
# HTTP, without authentication: ENDPOINT and BUCKET come from the
# access Secret, and its credentials are not used. Real GCS is tested
# with s3.sh.

api="http://$ENDPOINT/storage/v1/b/$BUCKET/o"

http() { curl -sS -f --max-time 15 "$@" 2>/tmp/err; }

# round puts, reads back and compares object $1 (no slashes).
round() {
  http -o /dev/null -X POST -H 'Content-Type: text/plain' --data-raw "content of $1" \
    "http://$ENDPOINT/upload/storage/v1/b/$BUCKET/o?uploadType=media&name=$1" || return 1
  back="$(http "$api/$1?alt=media")" || return 1
  [ "$back" = "content of $1" ] || { echo "object $1 came back different" >/tmp/err; return 1; }
}

case "$MODE" in
use)
  key="use-$POD"
  round "$key" || { cat /tmp/err; fail "put and get in bucket $BUCKET"; }
  http "$api?prefix=$key" -o /tmp/list || { cat /tmp/err; fail "list bucket $BUCKET"; }
  grep -q "\"$key\"" /tmp/list || fail "the list of bucket $BUCKET lacks $key"
  http -o /dev/null -X DELETE "$api/$key" || { cat /tmp/err; fail "delete in bucket $BUCKET"; }
  # A list that answers, as the kind says, without the key.
  http "$api?prefix=$key" -o /tmp/list || { cat /tmp/err; fail "list bucket $BUCKET after the delete"; }
  grep -q '"storage#objects"' /tmp/list || fail "no object list after the delete"
  if grep -q "\"$key\"" /tmp/list; then fail "the list of bucket $BUCKET still has $key after the delete"; fi
  ok "put, get, list and delete in $BUCKET (emulator: the HMAC pair is not tested)"
  ;;
loop)
  i=0
  while :; do
    i=$((i + 1))
    if round "loop-$POD"; then step_ok "$i"; else step_fail "$i: $(tail -n 1 /tmp/err)"; fi
    sleep 1
  done
  ;;
*) fail "no mode $MODE for this driver" ;;
esac
