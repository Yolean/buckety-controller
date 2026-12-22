# Kafka workload, with the command line tools of the Apache Kafka
# image. Everything about the topic comes from the access Secret:
# TOPIC, BOOTSTRAP, and with per-access credentials USERNAME,
# PASSWORD, MECHANISM, SECURITY_PROTOCOL and CA_CRT.

bin=/opt/kafka/bin
export LOG_DIR=/tmp/logs
export KAFKA_HEAP_OPTS="-Xmx128m"
# The tools log to stderr, at WARN.
conf=/tmp/client.properties
: >"$conf"
if [ -n "${SECURITY_PROTOCOL:-}" ]; then
  {
    echo "security.protocol=$SECURITY_PROTOCOL"
    echo "sasl.mechanism=$MECHANISM"
    echo "sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required username=\"$USERNAME\" password=\"$PASSWORD\";"
  } >>"$conf"
  if [ -n "${CA_CRT:-}" ]; then
    printf '%s\n' "$CA_CRT" >/tmp/ca.crt
    { echo "ssl.truststore.type=PEM"; echo "ssl.truststore.location=/tmp/ca.crt"; } >>"$conf"
  fi
fi

produce() {
  "$bin/kafka-console-producer.sh" --bootstrap-server "$BOOTSTRAP" --topic "$TOPIC" \
    --command-config "$conf" 2>/tmp/producer.err
}

# consume prints records from the start of the topic until killed.
consume() {
  exec "$bin/kafka-console-consumer.sh" --bootstrap-server "$BOOTSTRAP" --topic "$TOPIC" \
    --from-beginning --group "$GROUP_PREFIX.$POD" --command-config "$conf" 2>/tmp/consumer.err
}

# wait_record waits for a record that starts with $1.
wait_record() {
  consume >/tmp/records &
  consumer=$!
  for _ in $(seq 1 90); do
    if grep -q "^$1" /tmp/records; then
      kill "$consumer" 2>/dev/null || true
      return 0
    fi
    kill -0 "$consumer" 2>/dev/null || break
    sleep 0.5
  done
  kill "$consumer" 2>/dev/null || true
  tail -n 5 /tmp/consumer.err
  return 1
}

case "$MODE" in
use)
  token="record-$POD"
  echo "$token" | produce || { tail -n 5 /tmp/producer.err; fail "produce to $TOPIC"; }
  # The console producer exits 0 whatever the broker answered, so
  # only the record coming back counts.
  wait_record "$token" || { tail -n 5 /tmp/producer.err; fail "the record produced to $TOPIC did not come back in 45s"; }
  ok "produced to and consumed from $TOPIC"
  ;;
reader)
  wait_record record- || fail "Reader could not consume from $TOPIC"
  # An idempotent producer without WRITE on any topic is refused for
  # the cluster (docs/kadm.md); this one meets the topic's ACLs.
  echo "enable.idempotence=false" >>"$conf"
  echo "record-by-reader" | produce || true
  if grep -q "TopicAuthorizationException\|Not authorized to access topics" /tmp/producer.err; then
    ok "Reader consumed; its produce was refused: TopicAuthorizationException"
  else
    tail -n 5 /tmp/producer.err
    fail "Reader's produce was not refused with an authorization error"
  fi
  ;;
loop)
  { i=0; while :; do i=$((i + 1)); echo "loop-$POD-$i"; sleep 1; done; } | produce &
  consume | while read -r line; do
    case "$line" in "loop-$POD-"*) step_ok "$line" ;; esac
  done
  tail -n 5 /tmp/consumer.err /tmp/producer.err
  step_fail "the consumer ended"
  ;;
until-revoked)
  login() {
    "$bin/kafka-topics.sh" --bootstrap-server "$BOOTSTRAP" --describe --topic "$TOPIC" \
      --command-config "$conf" >/tmp/out 2>&1
  }
  denied() { grep -q "SaslAuthenticationException" /tmp/out; }
  until_revoked
  ;;
esac
