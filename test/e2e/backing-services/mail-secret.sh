#!/usr/bin/env bash
#
# Creates the Secrets of the mail backing services and of the
# sendgrid backend's key slots:
#
#   mail/mail-ca              ca.crt of a test CA (the mailbridge
#                             backend's caSecretRef, and the CA
#                             mailbridge verifies the SMTP server with)
#   mail/mailbridge-tls       mailbridge's certificate, from that CA
#   mail/mailpit-tls          the SMTP server's certificate, same CA
#   mail/mailbridge-accounts  accounts.json with no accounts; the
#                             mailbridge driver owns its content from
#                             then on, so this script never rewrites it
#   <controller>/sendgrid-key-a, sendgrid-key-b
#                             apiKey: random test values in SendGrid's
#                             key shape, never valid at SendGrid
#
# Idempotent: what exists is kept. Never prints a key. Run before
# `kubectl apply -k test/e2e/backing-services/mail`. Needs openssl.

set -euo pipefail

CONTROLLER_NS="${CONTROLLER_NS:-buckety}"

for ns in mail "$CONTROLLER_NS"; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
done

d="$(mktemp -d)"
trap 'rm -rf "$d"' EXIT

has() { kubectl -n "$1" get secret "$2" >/dev/null 2>&1; }

# The CA's key is only ever in $d: a rerun with the Secrets present
# keeps them, and one without them makes a new CA and both
# certificates, so certificates and CA always match.
if ! has mail mail-ca || ! has mail mailbridge-tls || ! has mail mailpit-tls; then
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -keyout "$d/ca.key" -out "$d/ca.crt" -days 30 -subj '/CN=e2e mail CA' 2>/dev/null
  for host in mailbridge mailpit; do
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
      -keyout "$d/$host.key" -out "$d/$host.csr" -subj "/CN=$host.mail.svc.cluster.local" 2>/dev/null
    printf 'subjectAltName=DNS:%s.mail.svc.cluster.local,DNS:%s.mail.svc,DNS:%s.mail\nextendedKeyUsage=serverAuth\n' \
      "$host" "$host" "$host" >"$d/$host.ext"
    openssl x509 -req -in "$d/$host.csr" -CA "$d/ca.crt" -CAkey "$d/ca.key" \
      -set_serial "0x$(openssl rand -hex 8)" -days 30 -extfile "$d/$host.ext" \
      -out "$d/$host.crt" 2>/dev/null
  done
  # delete and create, not apply: apply would also store the data
  # in the last-applied-configuration annotation.
  kubectl -n mail delete secret mail-ca --ignore-not-found >/dev/null
  kubectl -n mail create secret generic mail-ca --from-file=ca.crt="$d/ca.crt" >/dev/null
  for host in mailbridge mailpit; do
    kubectl -n mail delete secret "$host-tls" --ignore-not-found >/dev/null
    kubectl -n mail create secret tls "$host-tls" --cert="$d/$host.crt" --key="$d/$host.key" >/dev/null
  done
  echo "created secrets mail/mail-ca, mail/mailbridge-tls, mail/mailpit-tls"
fi

if ! has mail mailbridge-accounts; then
  printf '{\n  "accounts": []\n}\n' >"$d/accounts.json"
  kubectl -n mail create secret generic mailbridge-accounts --from-file=accounts.json="$d/accounts.json" >/dev/null
  echo "created secret mail/mailbridge-accounts"
fi

gen() { printf 'SG.%s.%s' "$(head -c 16 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')" \
  "$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')"; }
for slot in a b; do
  if ! has "$CONTROLLER_NS" "sendgrid-key-$slot"; then
    gen | kubectl -n "$CONTROLLER_NS" create secret generic "sendgrid-key-$slot" --from-file=apiKey=/dev/stdin >/dev/null
    echo "created secret $CONTROLLER_NS/sendgrid-key-$slot"
  fi
done
