#!/usr/bin/env bash
#
# Runs the kadm driver's integration test
# (pkg/drivers/kadm/integration_test.go) against Apache Kafka in
# Docker: one KRaft broker with StandardAuthorizer and a SCRAM-SHA-512
# listener CLIENT, once as SASL_SSL and once as SASL_PLAINTEXT. CI
# runs this same script.
#
# The broker is set up the way per-access credentials expect:
#  - CLIENT is the only listener published. The controller (the test)
#    administers over it as the super user buckety-controller, like
#    any client.
#  - PLAINTEXT and CONTROLLER listen on localhost inside the
#    container only. buckety-controller's own credential is created
#    over PLAINTEXT from inside the broker, so it never crosses the
#    network, as an operator would with kubectl exec.
#  - With SASL_SSL, the broker's key store is a PEM file of the PKCS#8
#    key and the chain (cert-manager's CombinedPEM), and the test reads
#    the CA as the controller reads a CA Secret.
#
# Inputs (env):
#   KAFKA_IMAGE  Broker image. Default: apache/kafka 4.4.0 below.
#   PROTOCOLS    Space-separated. Default: "SASL_SSL SASL_PLAINTEXT".
#   KAFKA_HOST   Address the test reaches published ports at. Default:
#                the host of a tcp:// DOCKER_HOST, else 127.0.0.1.
#   KAFKA_PORT   Port of CLIENT, inside the container and published
#                as the same port, since the broker advertises it.
#                Default: a random port in 20000-29999.
#   KEEP         true leaves the containers running.
#
# Needs docker, go and openssl. Never prints a password.

set -euo pipefail

here() { cd "$(dirname "${BASH_SOURCE[0]}")" && pwd; }
REPO="$(cd "$(here)/../.." && pwd)"
KEEP="${KEEP:-false}"
KAFKA_IMAGE="${KAFKA_IMAGE:-apache/kafka:4.4.0@sha256:833b867a9585a141da455dc2b57431c65cbccb27f11c91f694444cca9f777e0f}"
PROTOCOLS="${PROTOCOLS:-SASL_SSL SASL_PLAINTEXT}"
if [[ -z "${KAFKA_HOST:-}" ]]; then
  KAFKA_HOST=127.0.0.1
  if [[ "${DOCKER_HOST:-}" == tcp://* ]]; then
    KAFKA_HOST="${DOCKER_HOST#tcp://}"
    KAFKA_HOST="${KAFKA_HOST%:*}"
  fi
fi
KAFKA_PORT="${KAFKA_PORT:-$(( 20000 + RANDOM % 10000 ))}"

log() { printf '[kafka-it] %s\n' "$*" >&2; }
fail() { printf '[kafka-it][FAIL] %s\n' "$*" >&2; exit 1; }

WORK="$(mktemp -d)"
CONTAINERS=()
cleanup() {
  if [[ "$KEEP" != true ]]; then
    for c in "${CONTAINERS[@]}"; do docker rm -f "$c" >/dev/null 2>&1 || true; done
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

# certs writes a CA and a broker certificate for KAFKA_HOST into
# $WORK/tls, as cert-manager lays out its Secret: ca.crt, and
# tls-combined.pem with the PKCS#8 key followed by the chain.
certs() {
  local d="$WORK/tls" san="DNS:localhost"
  mkdir -p "$d"
  if [[ "$KAFKA_HOST" =~ ^[0-9.]+$ ]]; then san="$san,IP:$KAFKA_HOST"; else san="$san,DNS:$KAFKA_HOST"; fi
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$d/ca.key" -out "$d/ca.crt" -days 1 \
    -subj '/CN=buckety kafka-it CA' 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -keyout "$d/tls.key" -out "$d/tls.csr" -subj '/CN=kafka-broker' 2>/dev/null
  printf 'subjectAltName=%s\nextendedKeyUsage=serverAuth,clientAuth\nkeyUsage=digitalSignature,keyEncipherment\n' "$san" >"$d/ext.cnf"
  openssl x509 -req -in "$d/tls.csr" -CA "$d/ca.crt" -CAkey "$d/ca.key" -set_serial "0x$(openssl rand -hex 8)" \
    -days 1 -extfile "$d/ext.cnf" -out "$d/tls.crt" 2>/dev/null
  openssl pkcs8 -topk8 -nocrypt -in "$d/tls.key" -out "$d/tls.pk8"
  cat "$d/tls.pk8" "$d/tls.crt" "$d/ca.crt" >"$d/tls-combined.pem"
  rm "$d/ca.key" "$d/tls.csr" "$d/ext.cnf" "$d/tls.key" "$d/tls.pk8"
  chmod 0644 "$d"/*
}

# start <name> <protocol>: creates the broker, copies the key store
# in (no bind mounts: the daemon may be remote), and starts it.
start() {
  local name="$1" protocol="$2" tls_env=()
  if [[ "$protocol" == SASL_SSL ]]; then
    tls_env=(
      -e KAFKA_LISTENER_NAME_CLIENT_SSL_KEYSTORE_TYPE=PEM
      -e KAFKA_LISTENER_NAME_CLIENT_SSL_KEYSTORE_LOCATION=/etc/kafka/tls/tls-combined.pem
    )
  fi
  # The listener is named CLIENT, not SASL_*: the image's configure
  # script expects a JAAS file for an advertised SASL_* listener name.
  docker create --name "$name" \
    -p "${KAFKA_PORT}:${KAFKA_PORT}" \
    -e CLUSTER_ID=buckety-kafka-it-000 \
    -e KAFKA_NODE_ID=1 \
    -e KAFKA_PROCESS_ROLES=broker,controller \
    -e KAFKA_CONTROLLER_QUORUM_VOTERS=1@localhost:9093 \
    -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER \
    -e "KAFKA_LISTENERS=PLAINTEXT://localhost:9092,CONTROLLER://localhost:9093,CLIENT://:${KAFKA_PORT}" \
    -e "KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://localhost:9092,CLIENT://${KAFKA_HOST}:${KAFKA_PORT}" \
    -e "KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,CLIENT:${protocol}" \
    -e KAFKA_INTER_BROKER_LISTENER_NAME=PLAINTEXT \
    -e KAFKA_SASL_ENABLED_MECHANISMS=SCRAM-SHA-512 \
    -e 'KAFKA_LISTENER_NAME_CLIENT_SCRAM___SHA___512_SASL_JAAS_CONFIG=org.apache.kafka.common.security.scram.ScramLoginModule required;' \
    -e KAFKA_AUTHORIZER_CLASS_NAME=org.apache.kafka.metadata.authorizer.StandardAuthorizer \
    -e 'KAFKA_SUPER_USERS=User:ANONYMOUS;User:buckety-controller' \
    -e KAFKA_AUTO_CREATE_TOPICS_ENABLE=false \
    -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1 \
    -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1 \
    -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1 \
    -e KAFKA_SHARE_COORDINATOR_STATE_TOPIC_REPLICATION_FACTOR=1 \
    -e KAFKA_SHARE_COORDINATOR_STATE_TOPIC_MIN_ISR=1 \
    -e KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS=0 \
    -e KAFKA_CONNECTIONS_MAX_REAUTH_MS=10000 \
    -e 'KAFKA_HEAP_OPTS=-Xmx512m -Xms512m' \
    "${tls_env[@]}" \
    "$KAFKA_IMAGE" >/dev/null
  if [[ "$protocol" == SASL_SSL ]]; then
    docker cp "$WORK/tls/." "$name:/etc/kafka/tls" >/dev/null
  fi
  docker start "$name" >/dev/null
}

wait_started() {
  local name="$1"
  for _ in $(seq 1 120); do
    if docker logs "$name" 2>&1 | grep -q 'Kafka Server started'; then
      return 0
    fi
    if [[ "$(docker inspect -f '{{.State.Running}}' "$name")" != true ]]; then
      docker logs --tail 50 "$name" >&2 || true
      fail "$name exited"
    fi
    sleep 1
  done
  docker logs --tail 50 "$name" >&2 || true
  fail "$name did not start in 120s"
}

# admin_credential <name> <password>: buckety-controller's credential,
# created from inside the broker over its localhost listener.
admin_credential() {
  docker exec -e "P=$2" "$1" bash -c \
    '/opt/kafka/bin/kafka-configs.sh --bootstrap-server localhost:9092 --alter --entity-type users --entity-name buckety-controller --add-config "SCRAM-SHA-512=[iterations=8192,password=$P]"' >/dev/null
}

failed=()
for protocol in $PROTOCOLS; do
  name="buckety-kafka-it-$$-$(tr 'A-Z_' 'a-z-' <<<"$protocol")"
  CONTAINERS+=("$name")
  log "=== ${KAFKA_IMAGE%@*} $protocol at ${KAFKA_HOST}:${KAFKA_PORT}"
  ca_env=()
  if [[ "$protocol" == SASL_SSL ]]; then
    rm -rf "$WORK/tls"
    certs
    ca_env=(BUCKETY_KAFKA_TEST_CA_FILE="$WORK/tls/ca.crt")
  fi
  start "$name" "$protocol"
  wait_started "$name"
  password="$(head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')"
  admin_credential "$name" "$password"
  if env BUCKETY_KAFKA_TEST_BOOTSTRAP="${KAFKA_HOST}:${KAFKA_PORT}" \
     BUCKETY_KAFKA_TEST_PROTOCOL="$protocol" \
     BUCKETY_KAFKA_TEST_ADMIN_PASSWORD="$password" \
     "${ca_env[@]}" \
     go -C "$REPO" test ./pkg/drivers/kadm -run '^TestIntegration$' -count=1 -v; then
    log "PASS $protocol"
  else
    log "FAIL $protocol"
    docker logs --tail 80 "$name" >&2 || true
    failed+=("$protocol")
  fi
  if [[ "$KEEP" != true ]]; then
    docker rm -f "$name" >/dev/null 2>&1 || true
  fi
done

if (( ${#failed[@]} > 0 )); then
  fail "failed with: ${failed[*]}"
fi
log "all PASS: $PROTOCOLS"
