# The acceptance suite

`test/acceptance` answers one question about a cluster that has
buckety-controller and its backends installed: do bucketies work
here? Run it after an install, after an upgrade of the controller or
of a backing service, or when a consumer reports that something does
not work.

For each backend it applies a `Buckety` and its `BucketyAccess`
objects in a namespace of its own, waits for them to be `Ready`, and
runs workloads that use the resource with nothing but the access
Secret, through `secretKeyRef`. It installs no controller and no
backing service, holds no admin credential, does not care which
implementation is behind a backend, and removes what it made, also
when a check fails or the run is interrupted.

It is not the e2e suite. `test/e2e` brings its own cluster, backing
services and controller build, and tests the controller; this one
tests an installation.

## Run it

```sh
go run ./test/acceptance --context my-cluster
go run ./test/acceptance --context my-cluster --scale-to-zero
```

There is no default for `--context`: the current context is not
assumed to be the cluster you mean.

| Flag | Meaning |
| --- | --- |
| `--context` | Required. The kube context of the cluster. |
| `--scale-to-zero` | Also test what holds while the controller is down (*Without the controller*). Off by default: meanwhile nobody can create or change a Buckety in the cluster. |
| `--backends a,b` | Only these backends. |
| `--config file` | Settings per backend (*Settings*). |
| `--controller-namespace`, `--controller-deployment` | Default `buckety` and `buckety-controller`. |
| `--results file` | The results file, default `acceptance-results.json`. |
| `--timeout` | The limit of each wait, image pulls included. Default 3m. |
| `--keep` | Leave the test namespaces standing, to look at. |

It prints a line per check, with `PASS`, `FAIL` or `SKIP`, the
seconds, and what it saw or why it did not look. The results file has
the same as JSON. The exit code is 0 when something passed and nothing
failed, 1 when a check failed, and 2 when nothing was tested. A skip
does not fail the run: read them, they say what this run does not
tell you. An interrupted run fails, with the checks it did not finish
skipped.

Backends are tested at the same time. A run over all seven drivers
took two to three minutes on a 4 CPU single-node cluster, with
the controller down for about 20 seconds of it. The longest is the
mail bridge, which learns of a new or a revoked key only when the
kubelet updates its accounts file, a minute or more for each.

## What it checks

| Check | What passes |
| --- | --- |
| `provision` | The Buckety and its accesses are `Ready`. |
| `secret` | Each access Secret has the keys that a workload of the driver reads. |
| `use` | A new pod uses the resource with the Secret, see below. |
| `reader-cannot-write` | Where the driver enforces roles (`mysql`, and `kadm` with `securityProtocol`): with a `Reader`'s Secret a pod can read, and its write is refused as not authorized. |
| `revoke` | Where each access has a credential of its own (`mysql`, `kadm` with `securityProtocol`, `mailbridge`): a pod uses a copy of the credential, the access is deleted, and the same pod is then refused, and stays refused. Any other failure than a refusal does not count. |
| `cleanup` | The CRs, and with them the topics, buckets, databases and realms, are deleted, and the namespace is gone. |

What `use` does:

| Driver | The workload |
| --- | --- |
| `kadm` | Produces a record and consumes it, in a consumer group. |
| `s3` | Puts, gets, lists and deletes an object. |
| `gcs` | The same over the S3 protocol with the Secret's HMAC pair. When the controller has `STORAGE_EMULATOR_HOST` set, over the JSON API without credentials instead, and the line says so. |
| `mysql` | Creates a table, inserts and selects. |
| `keycloak` | Reads the realm's discovery document and gets a token by client credentials. |
| `mailbridge` | Without `mailTo`: tries to send from an address that is not the Secret's, which the bridge refuses with 403 only when it accepted the key. No mail is sent. With `mailTo`: also sends one mail there, which must be accepted (202). |
| `sendgrid` | Without `mailTo` nothing: SendGrid documents no call that checks a key without sending mail, and a test should not cost reputation. The Secret is checked. With `mailTo`: sends one mail there. |

A workload passes only when it ends without an error and its log says
what it did: a log that is empty, or could not be read, is a failure.

## Without the controller

The controller is not in the data path. It has to be up when a
`Buckety` or `BucketyAccess` changes, and can be down while the
resources are used. `--scale-to-zero` tests that claim. It scales the
Deployment to zero, looks, and scales it back:

| Check | What passes |
| --- | --- |
| `down: running workload` | A pod that has used the resource since before the controller went down goes on, without one failed round. |
| `down: new pod` | A pod started now gets the Secret and uses the resource. |
| `down: apply a CR` | A new Buckety is refused or stored, whichever the webhook's `failurePolicy` says, and nothing else happens to it. |
| `down: delete a CR` | A deleted access stays, waiting for the controller, and its Secret with it. |
| `stayed down` | Nothing else scaled the Deployment up meanwhile. |
| `up: the CR is Ready` | The new Buckety and an access to it are `Ready`. |
| `up: the CR is gone` | The deleted access and its Secret are gone. |
| `up: Secrets unchanged` | The other Secrets are the same objects with the same content, after the controller has looked at their accesses. |

Before it scales down it looks at every Buckety and BucketyAccess in
the cluster, and refuses if one that is not its own is not `Ready` or
is being deleted: the controller has work then. The refusal is a
failed check, since the test that was asked for did not run.

The replica count is restored on every way out, an interrupt
included. Only a `kill -9` or a lost connection leaves the controller
down; the command that restores it is printed before the scaling. If
a GitOps tool manages the Deployment, pause it, or `stayed down`
fails.

### CR writes while the controller is down

The release's `ValidatingWebhookConfiguration` has `failurePolicy:
Fail`, and the controller is what answers the webhook. So while it is
down the API server refuses writes, instead of storing them for later:

| Write | While the controller is down |
| --- | --- |
| Create a Buckety or BucketyAccess | Refused: `failed calling webhook "validate.buckety.yolean.se"`, `no endpoints available` |
| Change one, its labels included | Refused |
| Client-side `kubectl apply` of an unchanged one | Accepted: nothing is sent |
| Server-side apply of an unchanged one, also as a dry run | **Refused** |
| Delete one | Accepted. It stays, held by the finalizer, until the controller is back |
| Remove the finalizer by hand | Refused |
| Delete the namespace | Accepted. It stays `Terminating` until the controller is back |
| Delete an access Secret | Accepted. It is not made again until the controller is back |

Nothing is lost or half done, and what uses the resources is not
affected. But a writer has to retry once the controller is back, and
a GitOps tool that applies or compares server-side reports an error
for any set of manifests with a Buckety in it for as long as the
controller is down, though nothing changed. The suite prints both as
`FINDING` when it sees them.

With `failurePolicy: Ignore`, or without the webhook, a CR is stored
without validation and the controller acts on it when it is back. The
suite then checks that: no status and no Secret while the controller
is down, `Ready` after.

## Settings

Without `--config` the suite reads which backends there are from the
controller's own config, in the Secret that its Deployment mounts, and
its drop-ins, as the controller reads them (README, *Drop-ins*). It
uses each backend's name, driver, `allowedNamePrefixes`, parameter
defaults and the few driver keys that decide what a Buckety on it must
look like. It neither decodes nor prints credentials.

`--config` names a file for what cannot be found, or should be
otherwise:

```yaml
backends:
- name: cluster-kafka
  test:
    parameters: {replicationFactor: "3", partitions: "1"}
- name: site-mail
  test:
    mailTo: postmaster@example.com
- name: archive
  test:
    skip: the bucket quota is used up
```

| Key under `test` | Meaning |
| --- | --- |
| `skip` | Leave the backend out, with this reason in the output. |
| `mailTo` | Recipient of test mail for `mailbridge` and `sendgrid`: one mail per `use` and `down: new pod`. |
| `parameters` | The test Bucketies' `spec.parameters`. |
| `accessParameters` | The test accesses' `spec.parameters`. For `keycloak`: `clientId`, by default the first confidential client in the backend's default realm snippet, one with a service account if there is one. |
| `name` | The test Bucketies' `spec.name` template. By default it has the namespace in it and starts with an allowed prefix. It must hold `${name}`, unless Bucketies may share the resource. |
| `emulator` | The `gcs` backend is an emulator. |

An operator who may not read the controller's config lists the
backends instead, with the same keys as in the controller's config:

```yaml
discover: false
backends:
- name: cluster-kafka
  driver: kadm
  allowedNamePrefixes: ["${namespace}."]
  config: {securityProtocol: SASL_SSL}
- name: cluster-mysql
  driver: mysql
```

The keys of `config` that the suite reads are `securityProtocol`
(`kadm`), `namePrefix` (`mysql`), `localPart` (mail) and
`snippets.configMap` (`keycloak`).

## What it needs

- `go`, and a kube context. No `kubectl`.
- The permissions in
  [`test/acceptance/rbac.yaml`](../test/acceptance/rbac.yaml); not
  cluster-admin. The wide one is to read Secrets in all namespaces,
  since RBAC cannot name namespaces that the suite is about to make.
- Room for up to four pods per backend at a time, and nodes that can
  pull the client images, pinned by digest in
  [`test/acceptance/profile.go`](../test/acceptance/profile.go): the
  Apache Kafka tools, the AWS CLI, the MariaDB client and curl. The
  pods comply with the `restricted` Pod Security Standard.
- Network policies that let a new namespace reach the backends, as
  they must let consumers.

The test's resources are named after its namespaces,
`bkacc-<run>-...`, and have `retentionPolicy: Delete`. If a run was
killed, delete what it left with

```sh
kubectl delete namespace -l buckety.yolean.se/acceptance-run
```

while the controller is up.

## What it does not tell you

- Whether the backing service is durable, fast or replicated, or
  whether tenants are isolated from each other beyond the role and
  revocation checks.
- Service account keys on `gcs` (`parameters.serviceAccount`): the
  workload uses the HMAC pair, and with `hmac: "false"` `use` is
  skipped.
- That a mail arrives. The bridge's or SendGrid's acceptance is the
  end of what is checked.
- What a longer downtime does: the controller is down for as long as
  the checks take, less than a minute.
- That a Secret stays unchanged over a longer time: it is compared
  within seconds of the restart.
- Access from another namespace (`sharedWith`), `bucketySelector`,
  adoption, `retentionPolicy: Retain` and parameter changes. The e2e
  suite tests those.

## Work on the suite

`test/acceptance/selftest/install.sh` makes an installation with a
backend for each driver in a throwaway cluster, out of `test/e2e`'s
backing services. `test/acceptance/selftest/faults.sh` then proves that
the suite can fail: it seeds one fault at a time and compares the
failed checks with those the fault must fail, no more and no fewer.

| Fault | Must fail |
| --- | --- |
| `none` | nothing |
| `password-changed`: the server has another password than the Secret | `mysql: use` |
| `wrong-key-in-secret`: a Secret gets a wrong key while the controller is down | `objects: down: new pod` |
| `backend-stopped` | `kafka-open: provision` |
| `backend-unreachable`: from when the controller is down | `mysql: down: new pod` and `down: running workload` |
| `controller-stopped` | `(controller): available` |
| `controller-idle`: available, the webhook answers, but it does not hold the lease | `provision` of every backend |
| `not-revoked`: the user is made again after its revocation | `mysql: revoke` |
| `controller-started`: something scales the controller up during the test | `(controller): stayed down` |
| `secret-reminted`: a Secret is replaced when the controller is back | `mysql: up: Secrets unchanged` |
| `others-pending`: another BucketyAccess waits for the controller | `(controller): scale to zero`, and the controller is left alone |

To add a driver: a workload script in `test/acceptance/workloads/`
with the modes of `prelude.sh`, and a case in `newProfile`
(`profile.go`).
