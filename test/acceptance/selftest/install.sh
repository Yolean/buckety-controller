#!/usr/bin/env bash
#
# Makes an installation to run the acceptance suite against: the
# backing services of test/e2e, an Apache Kafka with per-access
# credentials, and the controller with a backend for each driver at
# once. For work on the suite itself; the suite needs none of this in
# a cluster that has a controller and backends.
#
# Inputs (env):
#   KUBE_CONTEXT      Context of a throwaway cluster. Required.
#   CONTROLLER_IMAGE  Image reference with a tag, pullable by the
#                     cluster. Required.
#
# Idempotent. Needs kubectl, jq and openssl. Never prints a password.

set -euo pipefail

here() { cd "$(dirname "${BASH_SOURCE[0]}")" && pwd; }
HERE="$(here)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${KUBE_CONTEXT:?context of a throwaway cluster}" "${CONTROLLER_IMAGE:?controller image with a tag}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK" "$HERE/.work"' EXIT

# The e2e scripts take the cluster from KUBECONFIG's current context.
kubectl config view --raw --minify --flatten --context "$KUBE_CONTEXT" >"$WORK/kubeconfig"
chmod 0600 "$WORK/kubeconfig"
export KUBECONFIG="$WORK/kubeconfig"

has() { kubectl -n "$1" get secret "$2" >/dev/null 2>&1; }

backing="$REPO/test/e2e/backing-services"
kubectl apply -f "$backing/namespaces.yaml"
"$backing/mariadb-secret.sh"
"$backing/keycloak-secret.sh"
"$backing/mail-secret.sh"
kubectl create namespace kafka --dry-run=client -o yaml | kubectl apply -f -

if ! has kafka kafka-tls; then
  d="$WORK/tls"; mkdir -p "$d"
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$d/ca.key" -out "$d/ca.crt" -days 30 -subj '/CN=selftest kafka CA' 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -keyout "$d/tls.key" -out "$d/tls.csr" -subj '/CN=kafka' 2>/dev/null
  printf 'subjectAltName=DNS:kafka.kafka.svc.cluster.local\nextendedKeyUsage=serverAuth,clientAuth\n' >"$d/ext.cnf"
  openssl x509 -req -in "$d/tls.csr" -CA "$d/ca.crt" -CAkey "$d/ca.key" -set_serial "0x$(openssl rand -hex 8)" \
    -days 30 -extfile "$d/ext.cnf" -out "$d/tls.crt" 2>/dev/null
  { openssl pkcs8 -topk8 -nocrypt -in "$d/tls.key"; cat "$d/tls.crt" "$d/ca.crt"; } >"$d/tls-combined.pem"
  kubectl -n kafka create secret generic kafka-tls --from-file="$d/ca.crt" --from-file="$d/tls-combined.pem" >/dev/null
fi
if ! has buckety kafka-buckety; then
  head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n' \
    | kubectl -n buckety create secret generic kafka-buckety --from-file=password=/dev/stdin >/dev/null
fi

# The suite needs no MinIO, and neither does this installation.
kubectl kustomize "$backing" >"$WORK/backing.yaml"
kubectl apply -f "$WORK/backing.yaml" -l 'app notin (minio)'
kubectl -n blobs delete deploy/minio svc/minio --ignore-not-found
kubectl apply -k "$backing/keycloak"
kubectl apply -k "$backing/mail"
kubectl apply -f "$HERE/kafka.yaml"

kubectl -n redpanda rollout status statefulset/redpanda --timeout=300s
kubectl -n blobs rollout status deploy/versitygw --timeout=300s
kubectl -n blobs rollout status deploy/fake-gcs --timeout=300s
kubectl -n mysql rollout status statefulset/mariadb --timeout=300s
kubectl -n mail rollout status deploy/mailpit --timeout=300s
kubectl -n mail rollout status deploy/mailbridge --timeout=300s
kubectl -n kafka rollout status statefulset/kafka --timeout=300s
kubectl -n keycloak rollout status deploy/keycloak --timeout=600s
kubectl -n keycloak wait --for=condition=complete job/keycloak-bootstrap --timeout=300s

# The password is expanded in the pod, from stdin.
# shellcheck disable=SC2016
kubectl -n buckety get secret kafka-buckety -o jsonpath='{.data.password}' | base64 -d \
  | kubectl -n kafka exec -i kafka-0 -- bash -c \
    'KAFKA_HEAP_OPTS=-Xmx128m /opt/kafka/bin/kafka-configs.sh --bootstrap-server localhost:9092 --alter --entity-type users --entity-name buckety-controller --add-config "SCRAM-SHA-512=[iterations=8192,password=$(cat)]"'

kubectl -n buckety create secret generic buckety-controller-config \
  --from-file=buckety-controller.yaml="$HERE/controller-config.yaml" --dry-run=client -o yaml | kubectl apply -f -
# Generated here since kustomize wants the paths relative.
mkdir -p "$HERE/.work"
printf '%s\n' 'resources: [../../../e2e/overlay]' \
  'patches: [{path: controller-patch.yaml}]' \
  "images: [{name: ghcr.io/yolean/buckety-controller, newName: ${CONTROLLER_IMAGE%:*}, newTag: \"${CONTROLLER_IMAGE##*:}\"}]" \
  >"$HERE/.work/kustomization.yaml"
cp "$HERE/controller-patch.yaml" "$HERE/.work/"
# Jobs that ran do not run again on apply, and an apply can reset the
# caBundle that they patched in.
kubectl -n buckety delete job buckety-webhook-certgen-create buckety-webhook-certgen-patch --ignore-not-found
kubectl apply -k "$HERE/.work"
kubectl -n buckety wait --for=condition=complete job/buckety-webhook-certgen-patch --timeout=180s
kubectl -n buckety rollout restart deploy/buckety-controller
kubectl -n buckety rollout status deploy/buckety-controller --timeout=180s
