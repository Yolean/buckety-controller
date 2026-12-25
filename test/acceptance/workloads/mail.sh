# Mail workload: POST ENDPOINT/v3/mail/send with API_KEY, from MAILBOX,
# trusting CA_CRT when there is one, all from the access Secret. MAIL_TO
# is the recipient the operator configured, empty for none.
#
# Without a recipient no mail is sent. A mailbridge is then asked to
# send from an address that no account may use: it checks the key
# first (401) and the sender after (403), so 403 says that the key is
# accepted. SendGrid has no such refusal.

ca=""
if [ -n "${CA_CRT:-}" ]; then printf '%s\n' "$CA_CRT" >/tmp/ca.crt; ca="--cacert /tmp/ca.crt"; fi
printf 'Authorization: Bearer %s\n' "$API_KEY" >/tmp/auth

# send posts a mail from $1 to $2 and prints the HTTP status, 000 when
# there was none. The body is in /tmp/out.
# shellcheck disable=SC2086 # $ca is empty or two words
send() {
  curl -sS --max-time 30 $ca -o /tmp/out -w '%{http_code}' -H @/tmp/auth -H 'Content-Type: application/json' \
    --data "{\"personalizations\":[{\"to\":[{\"email\":\"$2\"}]}],\"from\":{\"email\":\"$1\"},\"subject\":\"buckety acceptance test $POD\",\"content\":[{\"type\":\"text/plain\",\"value\":\"Sent by the buckety-controller acceptance suite. No action needed.\"}]}" \
    "$ENDPOINT/v3/mail/send" 2>/tmp/err || true
}
probe() { send "not-$MAILBOX" nobody@example.com; }

case "$MODE" in
use)
  if [ "$DRIVER" = mailbridge ]; then
    # The bridge knows a new key once the kubelet has updated its
    # accounts file, about a minute.
    for _ in $(seq 1 75); do
      code="$(probe)"
      [ "$code" = 401 ] || break
      sleep 2
    done
    [ "$code" = 403 ] || { cat /tmp/err /tmp/out; fail "from an address that is not the Secret's: HTTP $code, want 403"; }
  fi
  if [ -n "$MAIL_TO" ]; then
    code="$(send "$MAILBOX" "$MAIL_TO")"
    [ "$code" = 202 ] || { cat /tmp/err /tmp/out; fail "send as $MAILBOX: HTTP $code, want 202"; }
    ok "a mail from $MAILBOX was accepted (202)"
  fi
  ok "the key is accepted, and refused another sender (403); no mail sent: no mailTo configured"
  ;;
loop)
  i=0
  while :; do
    i=$((i + 1))
    code="$(probe)"
    if [ "$code" = 403 ]; then step_ok "$i"; else step_fail "$i: HTTP $code $(cat /tmp/err)"; fi
    sleep 1
  done
  ;;
until-revoked)
  export ACCEPT_TRIES=75 REVOKE_SECONDS=150
  login() { code="$(probe)"; [ "$code" = 403 ] && return 0; { echo; echo "HTTP $code $(cat /tmp/err)"; } >>/tmp/out; return 1; }
  denied() { [ "$code" = 401 ]; }
  until_revoked
  ;;
esac
