#!/usr/bin/env bash
#
# Creates the Secrets of the Keycloak backing service: the bootstrap
# admin's password (keycloak/keycloak-admin, read by Keycloak and its
# bootstrap Job and by the e2e asserts, through kubectl exec) and the
# controller's client secret (keycloak/keycloak-buckety, read by the
# bootstrap Job, copied to the controller namespace for
# ${KEYCLOAK_BUCKETY_CLIENT_SECRET}). Generated once; idempotent;
# never prints a value. Run before
# `kubectl apply -k test/e2e/backing-services/keycloak`.

set -euo pipefail

CONTROLLER_NS="${CONTROLLER_NS:-buckety}"

for ns in keycloak "$CONTROLLER_NS"; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
done

gen() { head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n'; }

if ! kubectl -n keycloak get secret keycloak-admin >/dev/null 2>&1; then
  gen | kubectl -n keycloak create secret generic keycloak-admin --from-file=password=/dev/stdin >/dev/null
  echo "created secret keycloak/keycloak-admin"
fi
if ! kubectl -n keycloak get secret keycloak-buckety >/dev/null 2>&1; then
  gen | kubectl -n keycloak create secret generic keycloak-buckety --from-file=client-secret=/dev/stdin >/dev/null
  echo "created secret keycloak/keycloak-buckety"
fi

# create/replace, not apply: apply would also store the data in the
# last-applied-configuration annotation.
verb=create
kubectl -n "$CONTROLLER_NS" get secret keycloak-buckety >/dev/null 2>&1 && verb=replace
kubectl -n keycloak get secret keycloak-buckety -o json \
  | jq --arg ns "$CONTROLLER_NS" '{apiVersion, kind, type, data, metadata: {name: .metadata.name, namespace: $ns}}' \
  | kubectl "$verb" -f - >/dev/null
echo "secret keycloak-buckety present in namespaces keycloak and $CONTROLLER_NS"
