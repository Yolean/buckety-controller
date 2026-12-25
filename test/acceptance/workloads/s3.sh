# S3 workload, with the AWS CLI. ENDPOINT, BUCKET, ACCESS_KEY_ID,
# SECRET_ACCESS_KEY and REGION come from the access Secret. Also used
# for gcs, whose Secret holds an HMAC pair for the same protocol and
# an endpoint without a scheme.

case "$ENDPOINT" in
http://* | https://*) export AWS_ENDPOINT_URL="$ENDPOINT" ;;
*) export AWS_ENDPOINT_URL="https://$ENDPOINT" ;;
esac
export AWS_ACCESS_KEY_ID="$ACCESS_KEY_ID" AWS_SECRET_ACCESS_KEY="$SECRET_ACCESS_KEY"
export AWS_REGION="${REGION:-us-east-1}"
export AWS_EC2_METADATA_DISABLED=true AWS_PAGER="" AWS_MAX_ATTEMPTS=3
# Checksums only where the API requires them: not every S3
# implementation accepts the CLI's default trailing checksums.
export AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required

s3() { aws s3api --cli-connect-timeout 5 --cli-read-timeout 15 "$@"; }

# round puts, reads back and compares object $1.
round() {
  echo "content of $1" >/tmp/object
  rm -f /tmp/back
  s3 put-object --bucket "$BUCKET" --key "$1" --body /tmp/object >/tmp/out 2>&1 || return 1
  s3 get-object --bucket "$BUCKET" --key "$1" /tmp/back >/tmp/out 2>&1 || return 1
  [ "$(cat /tmp/back)" = "content of $1" ] || { echo "object $1 came back different" >/tmp/out; return 1; }
}

keys() { s3 list-objects-v2 --bucket "$BUCKET" --prefix "$1" --query 'Contents[].Key' --output text; }

case "$MODE" in
use)
  key="use/$POD"
  round "$key" || { tail -n 5 /tmp/out; fail "put and get in bucket $BUCKET"; }
  listed="$(keys "$key")" || fail "list bucket $BUCKET"
  [ "$listed" = "$key" ] || fail "the list of bucket $BUCKET has '$listed', want '$key'"
  s3 delete-object --bucket "$BUCKET" --key "$key" || fail "delete in bucket $BUCKET"
  # A list that answers without the key: an error is not an absence.
  listed="$(keys "$key")" || fail "list bucket $BUCKET after the delete"
  [ "$listed" = None ] || fail "the list of bucket $BUCKET still has '$listed' after the delete"
  ok "put, get, list and delete in $BUCKET"
  ;;
loop)
  i=0
  while :; do
    i=$((i + 1))
    if round "loop/$POD"; then step_ok "$i"; else step_fail "$i: $(tail -n 1 /tmp/out)"; fi
    sleep 1
  done
  ;;
*) fail "no mode $MODE for this driver" ;;
esac
