#!/usr/bin/env bash
#
# Proves that the acceptance suite can fail: seeds one fault at a time
# into the installation of install.sh, runs the suite, and compares the
# checks it reports as failed with the ones the fault must fail, no
# more and no fewer.
#
#   KUBE_CONTEXT=<context> test/acceptance/selftest/faults.sh [fault...]
#
# Without arguments every fault, after one run without any. Also the
# suite's --hook command, which seeds the faults that must arrive
# during a run: it is then called with an event, and FAULT set.
#
# OUT, default a new temporary directory, gets each run's output and
# results file. Needs go, kubectl and jq.

set -euo pipefail

: "${KUBE_CONTEXT:?context of the throwaway cluster that install.sh used}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
k() { kubectl --context "$KUBE_CONTEXT" "$@"; }

# mariadb runs the SQL on stdin as root, in the server's pod.
mariadb() { k -n mysql exec -i mariadb-0 -c mariadb -- mariadb -uroot --batch --skip-column-names; }

# mysql_unreachable waits until the mysql Service refuses connections
# three times in a row: a Service change takes a moment to reach the
# node, and a pod that starts before it does is not affected by it. Any
# error but 2002 and 2003 is an answer from the server.
mysql_unreachable() {
  k -n mysql exec mariadb-0 -c mariadb -- bash -c '
    start=$(date +%s%3N) n=0
    for _ in $(seq 1 150); do
      e="$(mariadb -h mysql.mysql.svc.cluster.local -u nobody --connect-timeout=1 -e "SELECT 1" 2>&1)"
      case "$e" in *"ERROR 2002"*|*"ERROR 2003"*) n=$((n + 1)) ;; *) n=0 ;; esac
      [ $n -lt 3 ] || { echo "mysql is unreachable after $(($(date +%s%3N) - start)) ms"; exit 0; }
      sleep 0.1
    done
    echo "mysql is still reachable"; exit 1'
}

controller() {
  k -n buckety scale deploy/buckety-controller --replicas="$1" >/dev/null
  if [[ "$1" == 0 ]]; then
    k -n buckety wait --for=delete pod -l app.kubernetes.io/name=buckety-controller --timeout=60s >/dev/null
  else
    k -n buckety rollout status deploy/buckety-controller --timeout=120s >/dev/null
  fi
}

# ---- faults that arrive during a run (the suite calls this) ----

hook() {
  local event="$1" backend="${2:-}" ns="${3:-}"
  # The namespace of a backend, for events that are not about one.
  ns_of() { k get ns -o name | sed -n "s|^namespace/\(bkacc-.*-[0-9]*$1\)$|\1|p"; }
  case "$FAULT/$event/$backend" in
  password-changed/provisioned/mysql)
    local user
    user="$(k -n "$ns" get bucketyaccess main -o jsonpath='{.status.principal}')"
    printf "ALTER USER '%s'@'%%' IDENTIFIED BY 'not-what-the-secret-has';\n" "${user%@*}" | mariadb
    echo "the server has another password for ${user%@*} than the Secret"
    ;;
  wrong-key-in-secret/controller-down/)
    # The controller would put it right at once if it ran.
    k -n "$(ns_of objects)" patch secret main-creds --type=merge -p '{"stringData":{"secretAccessKey":"wrong"}}'
    ;;
  backend-unreachable/controller-down/)
    k -n mysql patch service mysql --type=merge -p '{"spec":{"selector":{"app":"nothing"}}}'
    mysql_unreachable
    ;;
  backend-unreachable/controller-up/)
    k -n mysql patch service mysql --type=merge -p '{"spec":{"selector":{"app":"mariadb"}}}'
    ;;
  not-revoked/revoked/mysql)
    local user
    user="$(k -n "$ns" get secret revoked-copy -o jsonpath='{.data.username}' | base64 -d)"
    { printf "CREATE USER '%s'@'%%' IDENTIFIED BY '" "$user"
      k -n "$ns" get secret revoked-copy -o jsonpath='{.data.password}' | base64 -d
      printf "'; GRANT SELECT ON \`%s\`.* TO '%s'@'%%';\n" \
        "$(k -n "$ns" get secret revoked-copy -o jsonpath='{.data.database}' | base64 -d)" "$user"; } | mariadb
    echo "$user can log in again"
    ;;
  controller-started/controller-down/)
    (sleep 3; k -n buckety scale deploy/buckety-controller --replicas=1) >/dev/null 2>&1 &
    ;;
  secret-reminted/controller-up/)
    k -n "$(ns_of mysql)" delete secret main-creds
    ;;
  esac
}

if [[ -n "${FAULT:-}" ]]; then
  hook "$@"
  exit
fi

# ---- the runs ----

OUT="${OUT:-$(mktemp -d)}"
mkdir -p "$OUT"
go -C "$REPO" build -o "$OUT/acceptance" ./test/acceptance
bad=0

# expect <fault> <failed checks, one per line> <suite arguments...>
expect() {
  local fault="$1" want="$2" code=0 got
  shift 2
  echo "=== $fault"
  rm -f "$OUT/$fault.json"
  FAULT="$fault" "$OUT/acceptance" --context "$KUBE_CONTEXT" --hook "${BASH_SOURCE[0]}" \
    --results "$OUT/$fault.json" "$@" >"$OUT/$fault.log" 2>&1 || code=$?
  got="$(jq -r '.checks[] | select(.result == "fail") | .backend + ": " + .check' "$OUT/$fault.json" | sort)"
  want="$(sort <<<"$want")"
  grep '^FAIL ' "$OUT/$fault.log" | cut -c1-400 || true
  if [[ "$got" == "$want" && "$code" == "$([[ -n "$want" ]] && echo 1 || echo 0)" ]]; then
    echo "as expected: exit $code, $(jq -r '[.checks[] | select(.result == "pass")] | length' "$OUT/$fault.json") other checks passed"
  else
    echo "NOT AS EXPECTED: exit $code; failed: [${got//$'\n'/, }], want [${want//$'\n'/, }]; see $OUT/$fault.log"
    bad=$((bad + 1))
  fi
}

two=(--backends "mysql,objects")

none() { expect none "" "${two[@]}" --scale-to-zero; }

password-changed() { expect password-changed "mysql: use" "${two[@]}"; }

wrong-key-in-secret() { expect wrong-key-in-secret "objects: down: new pod" "${two[@]}" --scale-to-zero; }

backend-stopped() {
  k -n redpanda scale statefulset/redpanda --replicas=0 >/dev/null
  k -n redpanda wait --for=delete pod/redpanda-0 --timeout=60s >/dev/null
  expect backend-stopped "kafka-open: provision" --backends kafka-open,mysql --timeout 40s
  k -n redpanda scale statefulset/redpanda --replicas=1 >/dev/null
  k -n redpanda rollout status statefulset/redpanda --timeout=180s >/dev/null
}

backend-unreachable() {
  expect backend-unreachable $'mysql: down: new pod\nmysql: down: running workload' "${two[@]}" --scale-to-zero
}

controller-stopped() {
  controller 0
  expect controller-stopped "(controller): available" "${two[@]}"
  controller 1
}

# The Deployment is available and the webhook answers, but another
# holder has the lease, so nothing is reconciled.
controller-idle() {
  controller 0
  k -n buckety patch lease buckety-controller-leader --type=merge \
    -p "{\"spec\":{\"holderIdentity\":\"someone-else\",\"leaseDurationSeconds\":3600,\"renewTime\":\"$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)\"}}" >/dev/null
  controller 1
  expect controller-idle $'mysql: provision\nobjects: provision' "${two[@]}" --timeout 20s
  k -n buckety delete lease buckety-controller-leader >/dev/null
  controller 0
  controller 1
}

not-revoked() {
  expect not-revoked "mysql: revoke" "${two[@]}"
  echo "SELECT CONCAT('DROP USER \`', User, '\`@\`', Host, '\`;') FROM mysql.user WHERE User LIKE 'b\\_bkacc-%';" | mariadb | mariadb
}

controller-started() {
  expect controller-started "(controller): stayed down" "${two[@]}" --scale-to-zero
}

secret-reminted() { expect secret-reminted "mysql: up: Secrets unchanged" "${two[@]}" --scale-to-zero; }

# Somebody else's Buckety waits for the controller: it must not be
# scaled down.
others-pending() {
  k create namespace selftest-others >/dev/null
  printf '%s\n' 'apiVersion: buckety.yolean.se/v1alpha1' 'kind: BucketyAccess' 'metadata: {name: waiting, namespace: selftest-others}' \
    'spec: {bucketyRef: {name: not-there}, credentialsSecretName: waiting}' | k apply -f - >/dev/null
  local before after
  before="$(k -n buckety get pods -l app.kubernetes.io/name=buckety-controller -o jsonpath='{.items[*].metadata.uid}')"
  expect others-pending "(controller): scale to zero" "${two[@]}" --scale-to-zero
  after="$(k -n buckety get pods -l app.kubernetes.io/name=buckety-controller -o jsonpath='{.items[*].metadata.uid}')"
  [[ -n "$before" && "$before" == "$after" ]] || { echo "NOT AS EXPECTED: the controller's pod was replaced"; bad=$((bad + 1)); }
  k delete namespace selftest-others >/dev/null
}

all=(none password-changed wrong-key-in-secret backend-stopped backend-unreachable controller-stopped
  controller-idle not-revoked controller-started secret-reminted others-pending)
if (( $# == 0 )); then set -- "${all[@]}"; fi
for f in "$@"; do
  [[ " ${all[*]} " == *" $f "* ]] || { echo "no fault $f; there are: ${all[*]}" >&2; exit 2; }
  "$f"
done
echo "runs in $OUT"
(( bad == 0 )) || { echo "$bad not as expected"; exit 1; }
echo "all as expected"
