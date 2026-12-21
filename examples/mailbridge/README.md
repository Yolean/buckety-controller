# mailbridge driver examples

A sender as `Buckety`, a key to send as it through a
[mailbridge](https://github.com/Yolean/mailbridge) as
`BucketyAccess`. The contract and the decisions are in
[`docs/mail.md`](../../docs/mail.md); this page lists the e2e
scenarios and how to run them.

| Path | What |
| --- | --- |
| `happy-path/` | grant, the account in the accounts Secret, a send through the bridge, a refused from address, revoke |
| `shared-sender/` | two Bucketies on one address; deleting one leaves the other sending |
| `backend-stickiness/`, `driver-version/`, `misconfigured-startup/` | e2e scenarios whose bodies every driver shares (`test/e2e/lib.sh`) |

The backend config the scenarios run with is
[`test/e2e/configs/mailbridge.yaml`](../../test/e2e/configs/mailbridge.yaml).

## Running the e2e

The same harness as CI (`.github/workflows/e2e.yaml`), against a k3d
cluster with only the mail backing services: the published mailbridge
image, with Mailpit as its SMTP upstream over STARTTLS. It needs
Docker, k3d, kubectl, openssl, crane, contain, jq and Go. From the
repository root:

```sh
k3d registry create buckety-registry --port 0.0.0.0:5000
k3d cluster create buckety-e2e \
  --image rancher/k3s:v1.34.9-k3s1 \
  --registry-use k3d-buckety-registry:5000 \
  --k3s-arg "--disable=traefik@server:*" \
  --no-lb --wait

# A test CA and the certificates, the accounts Secret, and the
# sendgrid key slots (random test values).
test/e2e/backing-services/mail-secret.sh
kubectl apply -k test/e2e/backing-services/mail
kubectl -n mail rollout status deploy/mailpit --timeout=180s
kubectl -n mail rollout status deploy/mailbridge --timeout=180s

# The controller image, and the two the driver-version scenario
# rotates through.
scripts/build-image.sh dev target/oci-e2e
test/e2e/build-rotation-images.sh localhost:5000/yolean/buckety-controller

R=k3d-buckety-registry:5000/yolean/buckety-controller
IMPLEMENTATIONS=mailbridge,sendgrid \
OCI_DIR=target/oci-e2e PUSH_AS=localhost:5000/yolean/buckety-controller:dev \
CONTROLLER_IMAGE=$R:dev E2E_IMAGE_BASE=$R:dev \
E2E_IMAGE_PATCH=$R:dv-patch E2E_IMAGE_MAJOR=$R:dv-major \
  test/e2e/run.sh
```

`SCENARIOS=happy-path,shared-sender` runs only those directories.
