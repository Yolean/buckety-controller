# OpenID Connect workload: ISSUER, CLIENT_ID, CLIENT_SECRET, REALM and
# CA_CRT come from the access Secret.

ca=""
if [ -n "${CA_CRT:-}" ]; then printf '%s\n' "$CA_CRT" >/tmp/ca.crt; ca="--cacert /tmp/ca.crt"; fi
printf '%s' "$CLIENT_SECRET" >/tmp/client-secret

# status GETs or POSTs, leaves the body in /tmp/out and prints the
# HTTP status, 000 when there was none.
# shellcheck disable=SC2086 # $ca is empty or two words
status() { curl -sS --max-time 15 $ca -o /tmp/out -w '%{http_code}' "$@" 2>/tmp/err || true; }

# token asks for a token by client credentials. Prints what the answer
# was: token, no-service-account (the client and its secret are right,
# but the client may not use this grant) or the status.
token() {
  code="$(status "$ISSUER/protocol/openid-connect/token" --data grant_type=client_credentials \
    --data-urlencode "client_id=$CLIENT_ID" --data-urlencode client_secret@/tmp/client-secret)"
  if [ "$code" = 200 ] && grep -q '"access_token"' /tmp/out; then echo token
  elif grep -q '"unauthorized_client"' /tmp/out && grep -q -i 'service account' /tmp/out; then echo no-service-account
  else echo "HTTP $code $(head -c 200 /tmp/out) $(cat /tmp/err)"
  fi
}

case "$MODE" in
use)
  code="$(status "$ISSUER/.well-known/openid-configuration")"
  [ "$code" = 200 ] || { cat /tmp/err; fail "the discovery document of realm $REALM: HTTP $code"; }
  grep -q "\"issuer\":\"$ISSUER\"" /tmp/out || fail "the discovery document's issuer is not the Secret's"
  got="$(token)"
  case "$got" in
  token) ok "read the realm's discovery document and got a token as $CLIENT_ID" ;;
  no-service-account) ok "read the realm's discovery document; the secret of $CLIENT_ID is right, its client may not get tokens of its own" ;;
  *) fail "token for $CLIENT_ID: $got" ;;
  esac
  ;;
loop)
  i=0
  while :; do
    i=$((i + 1))
    got="$(token)"
    case "$got" in token | no-service-account) step_ok "$i" ;; *) step_fail "$i: $got" ;; esac
    sleep 1
  done
  ;;
*) fail "no mode $MODE for this driver" ;;
esac
