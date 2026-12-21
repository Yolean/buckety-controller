# keycloak driver examples

Keycloak realms as `Buckety`, an OpenID client's secret as
`BucketyAccess`. The design and the decisions are in
[`docs/keycloak.md`](../../docs/keycloak.md); this page is the setup,
the e2e scenarios, and how to run them.

| Path | What |
| --- | --- |
| `buckety-controller.yaml` | the backend config: in-cluster plain-HTTP `url`, the controller's client from env, `issuerBaseUrl`, the snippets ConfigMap and two declared parameters (`caSecret` commented out: only for an `https` `url` with a private CA) |
| `controller-env-patch.yaml` | the controller Deployment env the config reads |
| `platform/` | the snippets ConfigMap `realm-snippets` (`platform/snippets/`) and a Role with `get` on that one ConfigMap, for the controller's service account |
| `happy-path/`, `multi-consumer/`, `parameter-mutation/`, `oob-drift/`, `retention-policy/`, `naming-templates/`, `adoption/` | e2e scenarios for this driver's behaviour |
| `backend-stickiness/`, `driver-version/`, `misconfigured-startup/`, `scaled-to-zero/` | e2e scenarios whose bodies every driver shares (`test/e2e/lib.sh`) |

Each scenario's README says what it demonstrates. Where a scenario
of the SPEC (*End-to-end coverage*) reads differently for Keycloak,
it says why: a realm has no `defaultAccess` (happy-path), every
access is `role: Reader` (multi-consumer), and no parameter is
immutable (parameter-mutation). `docs/keycloak.md`, *E2E coverage*,
has the list.

## 1. The controller's client in the master realm

A confidential client with a service account, whose only role is the
master realm's `create-realm`, and (Keycloak 26.8 and later) the
client scope `kc-admin-api` as a default scope. The e2e bootstrap
Job, `test/e2e/backing-services/keycloak/bootstrap-job.yaml`, makes
one with `kcadm.sh`. Put its id and secret in a Secret
`keycloak-buckety` (keys `client-id`, `client-secret`) in the
controller's namespace.

## 2. Snippets and RBAC

```sh
kubectl apply -k examples/keycloak/platform
```

Edit `platform/snippets/` for the site: `base.json` and
`secure.json` are realm snippets, `20-oauth2-proxy.json`,
`30-spa.json` and `90-support-user.json` feature snippets. The
controller re-reads the ConfigMap within a minute of a change;
existing realms are not changed by it (the `SnippetDrift` condition
shows where they differ).

## 3. The backend

Merge `buckety-controller.yaml` into the controller's config and
`controller-env-patch.yaml` into its Deployment, then restart it.

The controller reaches Keycloak in-cluster over plain HTTP. That
suits a cluster whose CNI encrypts pod-to-pod traffic (WireGuard, as
Cilium offers it), which then leaves `caSecret` unset. Clients
outside the cluster use Keycloak's public host, `issuerBaseUrl`.

## 4. A realm and its client

```sh
kubectl -n tenant1 apply -f examples/keycloak/happy-path/buckety.yaml -f examples/keycloak/happy-path/access.yaml
```

The scenario's `spec.backend` is `keycloak`, the e2e backend
(`test/e2e/configs/keycloak.yaml`); with the config above it is
`site-realms`. The Secret `shop-openid` gets `realm`, `issuer`, `clientId` and
`clientSecret` (and `ca.crt` with `caSecret`).

## Running the e2e

The same harness as CI (`.github/workflows/e2e.yaml`), against a k3d
cluster with only the Keycloak backing service. It needs Docker,
k3d, kubectl, crane, contain, jq and Go. From the repository root:

```sh
k3d registry create buckety-registry --port 0.0.0.0:5000
k3d cluster create buckety-e2e \
  --image rancher/k3s:v1.34.9-k3s1 \
  --registry-use k3d-buckety-registry:5000 \
  --k3s-arg "--disable=traefik@server:*" \
  --no-lb --wait

# Keycloak 26.8 in dev mode, and the controller's client in master.
test/e2e/backing-services/keycloak-secret.sh
kubectl apply -k test/e2e/backing-services/keycloak
kubectl -n keycloak rollout status deploy/keycloak --timeout=600s
kubectl -n keycloak wait --for=condition=complete job/keycloak-bootstrap --timeout=300s

# The controller image, and the two the driver-version scenario
# rotates through.
scripts/build-image.sh dev target/oci-e2e
test/e2e/build-rotation-images.sh localhost:5000/yolean/buckety-controller

R=k3d-buckety-registry:5000/yolean/buckety-controller
IMPLEMENTATIONS=keycloak \
OCI_DIR=target/oci-e2e PUSH_AS=localhost:5000/yolean/buckety-controller:dev \
CONTROLLER_IMAGE=$R:dev E2E_IMAGE_BASE=$R:dev \
E2E_IMAGE_PATCH=$R:dv-patch E2E_IMAGE_MAJOR=$R:dv-major \
  test/e2e/run.sh

k3d cluster delete buckety-e2e
k3d registry delete k3d-buckety-registry
```

`SCENARIOS=adoption,oob-drift` runs a subset. With a remote Docker
host (`DOCKER_HOST=tcp://<host>:2376`) the registry's published port
is on that host: use `<host>:5000` instead of `localhost:5000` for
`PUSH_AS` and `build-rotation-images.sh`.

A run takes about 15 minutes on 4 CPUs. Failed scenarios leave their
namespace (`e2e-keycloak-keycloak-keycloak-<scenario>`) standing,
and each `assert.sh` runs again on its own against it:

```sh
E2E_NAMESPACE=<namespace> E2E_IMPLEMENTATION=keycloak \
E2E_ORIGINAL_CONFIG=test/e2e/configs/keycloak.yaml \
  bash examples/keycloak/<scenario>/assert.sh
```

The driver's integration test runs against the same Keycloak; the
header of `pkg/drivers/keycloak/integration_test.go` has the
commands.
