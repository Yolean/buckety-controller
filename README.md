# buckety-controller

A small in-cluster operator that provisions named resources on
backing services (Kafka topics, S3 buckets, MySQL databases,
Keycloak realms, mail senders) and
mints `secretKeyRef`-friendly credentials Secrets for consumers.

> **Status: v1alpha1 shipped.** Seven drivers (`kadm`, `s3`,
> `gcs`, `mysql`, `keycloak`, `mailbridge`, `sendgrid`) are implemented and covered by the e2e suite in CI. Every commit on
> `main` pins a reproducible image build in
> [`deploy/kustomize/release/`](./deploy/kustomize/release), and
> the same digest is pushed to `ghcr.io/yolean/buckety-controller`
> on merge.

This README is for **cluster maintainers** — the person deploying
and configuring the controller. End-user examples for consumers
(workload teams writing `Buckety` resources) live under
[`examples/`](./examples). The internal design contract is in
[`SPEC.md`](./SPEC.md).

## Compared to COSI, from an SRE perspective

Buckety was designed informed by an exploration of the
Container Object Storage Interface (COSI). COSI's two-resource
split (compartment + credential binding) and the property that
the controller is **not on the data path** are both inherited
here. The deviations are operational, not architectural:

- **Diagnosability.** Backend identities are operator-chosen
  (e.g. `tenant1.orders.v1` for a Kafka topic, `tenant1-orders`
  for an S3 bucket), not opaque controller-generated UIDs. The
  name you wrote shows up in dashboards, in `rpk topic list`,
  in `aws s3 ls`, and in the operator's logs.
- **Blast radius of config changes.** Each `Buckety` carries
  its own mutable parameters. A retention or partition-count
  change touches one resource. COSI's immutable `BucketClass`
  forces "rebuild everything in this class" cycles when a
  class-level setting needs to change.
- **Failure surface.** One controller binary with all drivers
  compiled in. No sidecar / Unix-socket dance, no per-driver
  Deployment to monitor. Scaling the controller to zero is
  safe by design — running workloads hold their credentials
  Secret directly, with stock `secretKeyRef` keys, so they
  don't need a JSON-blob parser to keep working while the
  controller is down.
- **Recovery.** Standard Kubernetes status conditions
  (`Ready`, `Reconciling`, `BackendUnavailable`,
  `ParameterDrift`, `BlockedByAccesses`) cover the diagnostic
  surface. Out-of-band drift on the backend is reapplied where
  the driver can, and surfaced as `ParameterDrift` where it
  cannot (a partition-count shrink, a bucket location).
- **Portability.** Backend choice (VersityGW vs MinIO vs AWS S3)
  is a deploy-time cluster-maintainer decision, not part of the
  API. Consumer YAML moves between clusters with different
  backing services unchanged, as long as a backend by the same
  name exists.

## Status

v1alpha1. Seven drivers shipped:

| Driver | Backing services | Notes |
| --- | --- | --- |
| `kadm` | Kafka-protocol brokers (Redpanda, Apache Kafka, Confluent) | Topic create/alter/delete. Driver 0.2 adds opt-in per-access credentials (`securityProtocol`): a SCRAM-SHA-512 user per access with ACLs by role, and `allowedNamePrefixes` to confine topic names per namespace; see [`docs/kadm.md`](./docs/kadm.md). |
| `s3` | S3-compatible (VersityGW, MinIO, AWS S3, Cloudflare R2, Hetzner, GCS interop) | Bucket create/delete. v1alpha1: all consumers receive the backend's root keys. |
| `gcs` | Google Cloud Storage via the native JSON API | Bucket create/update/delete with location, uniform bucket-level access, versioning and lifecycle parameters. Access Secrets carry a static HMAC pair (S3-protocol data path); all consumers receive the same pair. Driver 0.2 adds opt-in per-bucket service accounts (`parameters.serviceAccount`): a bucket-scoped GCP SA whose key JSON lands in each access Secret for OAuth2 bearer-token auth (`examples/gcs/service-account/`). |
| `mysql` | MariaDB 10.11+ and MySQL 8 | Database create/drop with `characterSet` and `collation` parameters. Each access gets its own user, with grants for its role on that one database (`Reader`: `SELECT`; `ReadWrite`: data and schema changes). Every name is confined to the backend's `namePrefix`; see [`docs/mysql.md`](./docs/mysql.md) for the account it needs and why. |
| `keycloak` | Keycloak 26 | Realm create/delete from JSON snippets in a ConfigMap the platform owns, with typed snippet parameters the backend declares; features (clients, users, groups, roles, identity providers) are added to existing realms by partial import, and differences between a realm and its realm snippets are reported as `SnippetDrift`, not changed. An access (`role: Reader`) reads the secret of a confidential client the snippets define; see [`docs/keycloak.md`](./docs/keycloak.md). |
| `mailbridge` | [mailbridge](https://github.com/Yolean/mailbridge), a SendGrid v3 send subset in front of an SMTP server or SendGrid | The mail family: a Buckety is a sender, `<name>@<the backend's domain>`. Each access gets a key of its own, whose hash and sender the driver writes into the bridge's accounts Secret; revoke removes it. See [`docs/mail.md`](./docs/mail.md). |
| `sendgrid` | SendGrid | The mail family, with the same Secret keys as `mailbridge`: every access gets the cluster's key from the active of two key slots and the region's API host; rotation is a slot switch and a restart. See [`docs/mail.md`](./docs/mail.md). |

e2e coverage in CI runs against Redpanda (`kadm`), VersityGW +
MinIO (`s3`), fake-gcs-server (`gcs`), MariaDB (`mysql`) and
Keycloak 26.8 (`keycloak`) and mailbridge with an SMTP upstream
(`mailbridge`, and `sendgrid`'s Secrets); driver integration tests against
Apache Kafka 4.4 (`kadm` per-access credentials), MariaDB and MySQL
(`mysql`) and Keycloak 26.8 (`keycloak`). The other listed S3
backends share the same client library and the same e2e shape; if
you hit a compatibility issue with one of them, please file an
issue. For `gcs`, behaviours the emulator cannot exercise (HMAC
auth enforcement, the 90-day window for disabling uniform
bucket-level access, the per-bucket serviceAccounts IAM surface)
are documented rather than e2e-gated.

Use `gcs` (not `s3` interop) when the controller should provision
GCS buckets: creation needs the project, and location / uniform
bucket-level access / versioning / lifecycle only exist on the
native API. Consumers see S3-compatible Secrets either way.

## How it works

1. **You** (the cluster maintainer) deploy the controller and
   write a config file listing named *backends*. Each backend
   wires one driver up to one backing-service instance.
2. **A consumer team** writes a `Buckety` in their namespace
   selecting one of your named backends. The controller
   provisions the topic / bucket on the backing service.
3. The same consumer (or another) writes a `BucketyAccess` to
   mint a `Secret` with the bootstrap/endpoint/credentials. The
   Secret has flat keys; `valueFrom.secretKeyRef` and
   `envFrom.secretRef` work without any client-side parsing.
4. The controller is **only required at provision/reconfigure/revoke**.
   Once a Secret exists, workloads talk to the backend directly.
   Scaling the controller to zero does not affect running consumers.

## Install

The operator publishes a kustomize "release" base alongside its
container image. Every commit on `main` carries a
`deploy/kustomize/release/` directory with the image pinned by
digest — CI rebuilds from source and asserts the pinned digest
matches before the publish job pushes that exact image to
`ghcr.io/yolean/buckety-controller`. The build is reproducible:
image and base ship together, and the pin in the commit you
vendor is the digest that was e2e-tested.

Vendor the release base into your platform repo:

```text
# your-platform/buckety-controller/upstream/
# Copy from Yolean/buckety-controller@<commit>:deploy/kustomize/release/.
# Refresh by re-copying when you bump to a newer commit.
```

Then overlay it with namespace and your config:

```yaml
# your-platform/buckety-controller/kustomization.yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: buckety
resources:
- upstream
secretGenerator:
- name: buckety-controller-config
  files:
  - buckety-controller.yaml         # next file in this folder
patches:
- path: deployment-patch.yaml       # env vars for ${VAR} interpolation
```

`secretGenerator` is preferred over a hand-rolled `Secret`
manifest: it hashes the file content into the Secret name, so a
config change triggers a controller-Pod rollout on the next
`kubectl apply` automatically.

### Without cert-manager

The base includes a `ValidatingWebhookConfiguration` whose CA is
injected by cert-manager (`cert-manager.io/inject-ca-from`), and
the webhook server needs a TLS Secret named
`buckety-controller-webhook-tls`. On clusters without
cert-manager, vendor `deploy/kustomize/release-tls-selfsigned/`
instead of `release/`: it adds two `kube-webhook-certgen` Jobs
that mint a self-signed serving certificate into that Secret and
patch the webhook's `caBundle`, with no external infrastructure
([`deploy/kustomize/webhook-certgen/README.md`](./deploy/kustomize/webhook-certgen/README.md)).
The e2e suite deploys the controller this way.

Running with `--enable-webhook=false` (and `webhook.yaml` dropped
from the overlay) is a last resort, not a recommended shape:
per-driver parameter and resolved-name validation then runs in
the reconcile loop and surfaces as `Ready=False` with reason
`InvalidParameters` or `NameInvalid` (plus a Warning Event)
instead of failing the apply, and driver-level parameter
immutability (a gcs bucket's `location`, its `serviceAccount`)
is not enforced at all. CRD-level CEL still enforces
`spec.backend` / `spec.name` / `bucketyRef` /
`credentialsSecretName` immutability and the `role` /
`retentionPolicy` enums regardless.

## Configure

The controller loads `buckety-controller.yaml` from a directory
passed via `-c <dir>` (same convention as `y-cluster -c <dir>`),
then any drop-ins (see *Drop-ins*). Strict YAML decode — typos in
keys are a startup error.

### Minimal example

```yaml
# buckety-controller.yaml
backends:

- name: cluster-kafka
  driver: kadm
  config:
    seedBrokers:
    - y-bootstrap.kafka.svc.cluster.local:9092

- name: cluster-objects
  driver: s3
  config:
    endpoint: http://y-s3-api.blobs.svc.cluster.local:9000
    region: us-east-1
    forcePathStyle: true
    accessKeyID:     ${VERSITYGW_ROOT_ACCESSKEY}
    secretAccessKey: ${VERSITYGW_ROOT_SECRETKEY}

- name: gcs-objects
  driver: gcs
  config:
    project: my-gcp-project
    # Static S3-interop HMAC pair written to access Secrets;
    # mint out of band with: gcloud storage hmac create <sa-email>
    accessKeyID:     ${GCS_HMAC_ACCESS_ID}
    secretAccessKey: ${GCS_HMAC_SECRET}
    # Optional: per-bucket service accounts (parameters.serviceAccount).
    # Use a DEDICATED identity project - key creation equals
    # impersonation, so the controller's SA-admin grants must not
    # extend to projects with unrelated identities. See
    # examples/gcs/service-account/ for required grants.
    # serviceAccounts:
    #   project: my-buckety-identities

- name: cluster-mysql
  driver: mysql
  config:
    host: mysql.mysql.svc.cluster.local
    adminUser: buckety
    adminPassword: ${MYSQL_BUCKETY_PASSWORD}
    # Every database and user the driver touches starts with this;
    # the account's grants are scoped to it. See docs/mysql.md.
    namePrefix: b_
```

The mysql backend's account and its first-boot creation from a
Secret are in [`examples/mysql/`](./examples/mysql). `CREATE USER`
cannot be scoped by name on MariaDB or MySQL, so the driver refuses
every database and user outside `namePrefix`; keep accounts that
matter on an instance the controller has no backend for.

Access Secrets carry the S3-interop `endpoint` (a bare host - the
scheme is the consumer's choice) and `region`, derived per bucket
from its location: `storage.<region>.rep.googleapis.com` for
regional buckets, the global host for multi-regions. Config
`endpoint`/`region` overrides exist for emulators.

The gcs control plane authenticates separately, via Application
Default Credentials: mount a service-account JSON key and set
`GOOGLE_APPLICATION_CREDENTIALS` on the controller Deployment
(Workload Identity also works where it exists). That service
account needs bucket create/get/update/delete on the project;
the HMAC pair above is data-plane only.

### Credentials via `${VAR}`

Fields tagged `envsubst:"true"` in each driver's config struct
support shell-style interpolation:

```text
${VAR}              required; controller exits non-zero if VAR is unset
${VAR:-default}     optional with default
$$                  literal $
```

Fields not tagged that contain `${...}` are also rejected at load.
This is the y-cluster `pkg/envsubst` forward-compatibility guard —
tagging a field is a commitment, anything else getting expansion
"for free" would surprise a later version.

For each driver, the documented config schema marks which fields
accept env substitution. Typically: credential fields only. Wire
them up via the controller Deployment's env:

```yaml
# deployment-patch.yaml
spec:
  template:
    spec:
      containers:
      - name: controller
        env:
        - name: VERSITYGW_ROOT_ACCESSKEY
          valueFrom:
            secretKeyRef: { name: versitygw-server, key: root-accesskey }
        - name: VERSITYGW_ROOT_SECRETKEY
          valueFrom:
            secretKeyRef: { name: versitygw-server, key: root-secretkey }
```

Rotating a credential means rotating the Secret AND re-rolling
the controller Pod. Hot-reload of the config file is not
supported in v1alpha1.

### Backend naming

You pick backend names; they're the consumer-facing surface.
Conventions that have worked:

- Purpose-based: `cluster-kafka`, `cluster-objects`, `tenant1-objects`.
- The same name across clusters that play the same role —
  consumer YAML is portable as long as a backend by that name
  exists on the target cluster. The driver behind the name can
  differ (a dev cluster might run MinIO; prod might run VersityGW).

### Drop-ins

As with a conf.d directory, the controller then reads every
`*.yaml` in the directory beside `-c`'s with the suffix `.d`:
`/etc/buckety.d` for `/etc/buckety`, or the directory that
`--config-d` names. Files are read in lexical order, so a numeric
prefix such as `50-` orders them. Each holds `backends:` like the
main file and adds its entries. A backend name that a later file
defines again replaces the earlier entry as a whole, and the
controller logs `backend replaced by a later file` for it. A name
repeated within one file is an error. Names that start with a dot
are skipped, as are other suffixes; a missing directory means no
drop-ins. Each file is decoded and `${VAR}`-substituted on its own,
so YAML anchors don't reach across files.

The release base mounts the optional Secret
`buckety-controller-config-d` there. A kustomization adds a
drop-in with its own key, and layers merge their keys into the one
Secret, which keeps its content hash, so a change rolls the
controller out:

```yaml
# a cluster on top of a base that writes buckety-controller.yaml
secretGenerator:
- name: buckety-controller-config-d
  behavior: merge   # leave out in the first kustomization that adds one
  files:
  - 50-cluster.yaml
```

Drop-ins have a directory of their own, not a subdirectory of `-c`'s,
because a Secret volume is read-only and can't hold another
volume's mount point.

### Schemas

Every driver publishes two JSON Schemas, generated from its Go
types using the y-cluster schema toolchain:

- The `config:` block (used in this file).
- The `spec.parameters` shape for `Buckety` resources (used by
  the controller's admission webhook).

Schemas are published at stable GitHub raw URLs under
`pkg/drivers/<driver>/schema/`. For the config file as a whole
(the `backends:` list shape), a third schema lives at
`pkg/config/schema/buckety-controller.schema.json`. Add a header
to your config file so your editor validates as you type:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Yolean/buckety-controller/main/pkg/config/schema/buckety-controller.schema.json
```

The per-driver schemas describe each backend's `config:` block and
the `spec.parameters` shape; the controller enforces both at
startup and at admission regardless of editor support.

## Use (consumer view)

A workload team writes:

```yaml
apiVersion: buckety.yolean.se/v1alpha1
kind: Buckety
metadata:
  name: orders
  namespace: tenant1
spec:
  backend: cluster-kafka
  parameters:
    partitions: "12"
    config.retention.ms: "604800000"
  retentionPolicy: Retain
  # Optional: a single-consumer shortcut. Omit to author the
  # BucketyAccess resource(s) separately.
  defaultAccess:
    role: ReadWrite
    credentialsSecretName: orders-topic
```

The controller creates the Kafka topic and mints Secret
`orders-topic` in namespace `tenant1`:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: orders-topic
  namespace: tenant1
type: Opaque
data:
  bootstrap: <base64>
  topic:     <base64>      # the actual topic name on the broker
```

The workload references it directly:

```yaml
env:
- name: KAFKA_BOOTSTRAP
  valueFrom:
    secretKeyRef: { name: orders-topic, key: bootstrap }
- name: KAFKA_TOPIC
  valueFrom:
    secretKeyRef: { name: orders-topic, key: topic }
```

For multi-consumer / different-role setups, drop `defaultAccess`
and author one `BucketyAccess` per consumer — see
[`examples/kadm/multi-consumer/`](./examples/kadm/multi-consumer).

When you remove `defaultAccess`, the controller deletes the
implicit `BucketyAccess` it materialised and its Secret is
garbage-collected via owner-ref. If your explicit
`BucketyAccess` reuses the same `credentialsSecretName`,
consumers see a brief gap during the swap as the implicit Secret
is removed before the explicit one materialises. Pick fresh
Secret names, or remove `defaultAccess` in one apply and add the
explicit `BucketyAccess` in a second apply, if zero-gap matters.
See [`SPEC.md`](./SPEC.md#implicit-access-defaultaccess) for the
full lifecycle.

> **`role` is advisory in v1alpha1, except for `mysql` and for
> `kadm` with `securityProtocol`.**
> `BucketyAccess.spec.role` accepts `Reader`, `Writer`, or
> `ReadWrite`, but the s3 and gcs drivers, and kadm without
> `securityProtocol`, do not scope credentials per role.
> Every Secret minted for the same `Buckety` carries identical
> root credentials regardless of `role`. The controller surfaces
> a `ScopingNotImplemented=True` condition on each affected
> `BucketyAccess` (visible via `kubectl describe bucketyaccess`)
> so the gap is honest, not silent. Scoped S3 credentials (IAM
> users) are v1alpha2 work. Until then, treat `role` as
> documentation of intent, not enforcement. The `mysql` driver
> does enforce it: each access is its own database user with
> grants for its role, and `Writer` is refused. So does `kadm` with
> `securityProtocol`: each access is its own SCRAM user with ACLs
> for its role ([`docs/kadm.md`](./docs/kadm.md)).

S3 is the same shape; see [`examples/s3/`](./examples/s3).

### Naming templates

For platform-conformant naming (region prefix, tenant
namespace, zero-padded generation), use a template in
`spec.name` instead of letting it default to `metadata.name`:

```yaml
spec:
  name: "${backend.zone}.${namespace}.${name}.v${label['yolean.se/generation']}"
  # resolves at first reconcile to e.g. eu.tenant1.orders.v003
```

The full set of substitution variables and the resolution rules
are in [`SPEC.md`](./SPEC.md#naming-templates).

### Sharing across namespaces

A `Buckety` can admit accesses in other namespaces with
`spec.sharedWith`, by a label selector on the access's Namespace and
the roles it may hold:

```yaml
spec:
  sharedWith:
  - namespaceSelector:
      matchLabels:
        kubernetes.io/metadata.name: platform
    roles: [Writer]
```

An access in another namespace then names it with
`bucketyRef.namespace`, and gets its Secret, and with `mysql` or
`kadm` with `securityProtocol` its own credential, in its own
namespace. Or one access selects many Bucketies by label
(`bucketySelector` with `backend`, `kadm` only): one principal and
one Secret, granted every matching Buckety that shares with it, as
when one producer writes each tenant's topic. Removing an entry or
a label revokes. Select namespaces by `kubernetes.io/metadata.name`
unless only the cluster operator can label them. See
[`SPEC.md`](./SPEC.md#sharing-across-namespaces) and
[`examples/kadm/shared-with/`](./examples/kadm/shared-with).

## Resources

- `Buckety` — a topic / bucket / MySQL database. Selects
  a backend by name. Carries mutable parameters; the controller
  reconciles drift to the backing service.
- `BucketyAccess` — a Secret request. Each one mints exactly one
  Secret in the same namespace as the `BucketyAccess`. Multiple
  accesses can target the same Buckety (in v1alpha1 they all
  receive identical credentials, except with `mysql`, where each
  gets its own user, and `kadm` with `securityProtocol`, where each
  gets its own SCRAM user).

Both kinds are namespaced. An access reaches a `Buckety` in another
namespace only when the Buckety's `sharedWith` admits it.

## Check an installation

Once the controller and its backends are installed, the acceptance
suite tells whether bucketies work in that cluster. For each backend
in the controller's config it applies a `Buckety` and accesses in a
namespace of its own, runs workloads that use the resource with
nothing but the access Secret, and removes what it made:

```sh
go run ./test/acceptance --context my-cluster
```

With `--scale-to-zero` it also scales the controller down and back,
and checks that running workloads and new pods use their resources
meanwhile, and that the controller catches up afterwards. Do that
when nobody needs to change a Buckety: with the webhook's
`failurePolicy: Fail`, the API server refuses such writes while the
controller is down, server-side applies of unchanged ones included.

It installs nothing, needs no admin credential of a backing service,
and takes a few minutes.
[`docs/acceptance.md`](./docs/acceptance.md) has the checks, the
settings, the permissions it needs and what it does not tell.

## Troubleshooting

Standard conditions you'll see on resources:

- **`Ready=True`** — backend resource is in sync with spec, all
  Secrets minted.
- **`Reconciling=True`** — work in progress; check the message.
- **`BackendUnavailable=True`** — the `status.backend` recorded
  on this resource no longer exists in
  `buckety-controller.yaml`, or its driver changed. Restore the
  backend in config or migrate the resource (see *Migration*
  below).
- **`ParameterDrift=True`** — out-of-band change on the backend
  the driver can't reconcile in place (e.g. someone shrunk a
  Kafka partition count). Inspect, decide, and either recreate
  the resource or adjust the spec to match reality.
- **`BlockedByAccesses=True`** — a `Buckety` deletion is waiting
  for its `BucketyAccess` children to be removed first. Delete
  them explicitly; the controller does not cascade.
- **`ScopingNotImplemented=True`** — a `BucketyAccess` requested
  a per-consumer role/scope the v1alpha1 driver does not yet
  honour. The Secret still mints with the backend's root creds;
  this condition warns you that the scope you asked for is not
  enforced.
- **`Ready=False` reason `InvalidParameters`** — the driver
  rejected `spec.parameters` (or `NameInvalid` for a `spec.name`
  template resolving to an illegal topic/bucket name). With the
  webhook enabled these are normally rejected at apply time; the
  reconcile-loop check is what you see in webhook-disabled
  deployments, or when a `BucketyAccess` was authored before its
  `Buckety` existed.
- **`NameNotAllowed=True`** (Buckety) and **`Ready=False` reason
  `NameNotAllowed`** (BucketyAccess): the resolved name is outside
  the backend's `allowedNamePrefixes` and the Namespace's
  `buckety.yolean.se/allowed-name-prefixes` annotation, typically
  because the annotation was withdrawn. The backend resource is
  kept but not reconciled, and the accesses are revoked; restoring
  the annotation resumes both.
- **`Ready=False` reason `SecretConflict`** — the
  `credentialsSecretName` names a Secret this `BucketyAccess`
  does not own. The controller refuses to overwrite it (adopting
  it would clobber its data and later garbage-collect it). Delete
  the conflicting Secret or pick another name; the access recovers
  on the next periodic re-check.
- **Deletion hangs with `BackendUnavailable`** — a `Buckety` with
  `retentionPolicy: Delete` is being deleted while its backend is
  missing from `buckety-controller.yaml`. Removing the finalizer
  would silently orphan the backend resource, so the controller
  blocks. Restore the backend in config, or set
  `retentionPolicy: Retain` (mutable) to release the resource
  without backend cleanup.

Failure conditions are accompanied by Warning Events on
transition, so `kubectl describe buckety/<name>` (or
`bucketyaccess/<name>`) shows the history even after a condition
clears.

### Metrics

The controller serves Prometheus metrics on `--metrics-addr`
(default `:8080`, container port `metrics`): controller-runtime's
standard workqueue and reconcile metrics, plus these. Labels name
resources, never parameter values, so there is one series per
`Buckety` (per config key for the config counter).

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `buckety_parameter_drift` | gauge | `namespace`, `buckety`, `backend` | `1` while the `Buckety` has `ParameterDrift=True` (any driver), `0` otherwise; removed when the `Buckety` is deleted. |
| `buckety_kadm_partitions_added_total` | counter | `namespace`, `buckety`, `topic` | Partitions the `kadm` driver added to an existing topic because `parameters.partitions` asked for more than the topic had. |
| `buckety_kadm_config_changes_total` | counter | `namespace`, `buckety`, `topic`, `key` | Topic config keys (Kafka names, e.g. `retention.ms`) the `kadm` driver set on an existing topic because the broker's value differed from `config.<key>`. |
| `buckety_kadm_topic_config` | gauge | `namespace`, `buckety`, `topic`, `key`, `source` | Effective value of a topic config key as the broker reports it: `retention.ms`, `retention.bytes`, `delete.retention.ms`, `min.compaction.lag.ms`, `max.compaction.lag.ms`, `min.cleanable.dirty.ratio`, `segment.ms`, `segment.bytes`, `max.message.bytes`, `min.insync.replicas`. `source` is `topic` (an override on the topic), `broker` (broker or cluster config), `default` (built-in) or `unknown`. `-1` means unlimited for the retention keys. |
| `buckety_kadm_topic_cleanup_policy` | gauge | `namespace`, `buckety`, `topic`, `policy`, `source` | `1` for the topic's effective `cleanup.policy` (`delete`, `compact`, `compact,delete`), with `source` as above. |

The `kadm` driver reconciles partition increases and `config.*`
differences in place, on every reconcile and periodic re-check;
that matters most for topics claimed with `adoption: Adopt`, whose
first reconcile can change a production topic. The counters move
only after the broker accepted the change and never for values
that already match, so any increase means the controller modified
a topic. Each change is also an Event on the `Buckety`, reason
`PartitionsAdded` or `TopicConfigChanged`, with the message
`<parameter>: <old> -> <new> on "<topic>"`, and an info log line
`backend resource changed in place` carrying `parameter`, `old` and
`new`. The first reconcile of every `Buckety` logs
`backend resource claimed` once, with `provenance` (`Created` or
`Adopted`), `exists` and `empty` from the adoption inspection. A
reconcile that changes nothing logs nothing, so these two lines
are the record of what the controller took on and changed. A config counter that keeps rising for the same key means
the broker reports the value differently from how the spec writes
it, so every re-check sets it again; write the value in the
broker's form. A key the broker accepts but does not report at all
(Redpanda 24.2 with `min.compaction.lag.ms`) is set once per
controller process and then left alone while `config.<key>` keeps
the value the broker acknowledged, with one info log line saying
the broker does not report it; a change to the requested value is
set again.

Removing a `config.*` key from a `Buckety` does not revert it: the
topic keeps the value last applied, and the controller stops
managing it. What the broker would fall back to (its default, a
broker-level setting) is not something the controller can predict.
To make that visible, the admission webhook allows the apply with a
warning (`kubectl apply` prints it) naming the removed keys, and the
controller logs the same message once per such apply. To go back to
the broker's default, delete the override on the broker
(`kafka-configs --alter --delete-config`, `rpk topic alter-config
--delete`). `buckety_kadm_topic_config` with `source="topic"` shows
which overrides a topic still carries.

The two `buckety_kadm_topic_*` gauges say what retention,
compaction and size limits a topic actually has. A broker merges
topic overrides with its own config and defaults, so the
`Buckety`'s parameters do not tell: a topic whose spec says nothing
about `retention.ms` keeps records for as long as the broker's
default says (forever on a Kafka with `log.retention.hours=-1`,
7 days on a default Redpanda), and a key removed from the spec
stays on the topic as an override. They are configuration only;
the topic's state (sizes, offsets, partitions, replicas, lag)
belongs to Kafka exporters such as kminion. Values come from the
DescribeConfigs call every reconcile already makes, so they are as
fresh as the re-check cadence, and an alter the broker acknowledged
shows at once with `source="topic"`. A key the broker does not
report (Redpanda 24.2 with `min.compaction.lag.ms`) has no series.
A topic's series appear with the first reconcile that finds it
existing: shortly after the pass that created it (seconds to tens
of seconds, while the client's metadata catches up), or, after a
controller start, the first pass of its `Buckety`, which for a
settled `Buckety` can be up to one `--periodic-recheck` later. For example:

```promql
# topics of a Buckety name that will delete records by time
buckety_kadm_topic_config{buckety="orders-log",key="retention.ms"} != -1
# every topic-level override, whether its Buckety still sets it or not
buckety_kadm_topic_config{source="topic"}
```

Suggested alerts. The counters exist at `0` from the first
reconcile of a topic, so `increase()` catches later changes. The
first reconcile of a newly adopted `Buckety` (or the
first after a controller restart) can create a series and
increment it at once, and `increase()` needs an earlier sample to
see that; the `unless ... offset 1h` term covers series that are
new within the window and already above zero.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: buckety-controller
spec:
  groups:
  - name: buckety-controller
    rules:
    - alert: BucketyKafkaPartitionsAdded
      expr: |
        increase(buckety_kadm_partitions_added_total[1h]) > 0
        or
        (buckety_kadm_partitions_added_total > 0 unless buckety_kadm_partitions_added_total offset 1h)
      labels:
        severity: info
      annotations:
        summary: buckety-controller added partitions to topic {{ $labels.topic }} ({{ $labels.namespace }}/{{ $labels.buckety }})
    - alert: BucketyKafkaTopicConfigChanged
      expr: |
        increase(buckety_kadm_config_changes_total[1h]) > 0
        or
        (buckety_kadm_config_changes_total > 0 unless buckety_kadm_config_changes_total offset 1h)
      labels:
        severity: info
      annotations:
        summary: buckety-controller changed {{ $labels.key }} on topic {{ $labels.topic }} ({{ $labels.namespace }}/{{ $labels.buckety }})
    - alert: BucketyParameterDrift
      expr: buckety_parameter_drift == 1
      for: 10m
      labels:
        severity: warning
      annotations:
        summary: Buckety {{ $labels.namespace }}/{{ $labels.buckety }} has ParameterDrift; see kubectl describe buckety
```

The counters are per controller process: they restart from zero
with the Pod. All `buckety_kadm_*` series of a `Buckety` are
removed once it is deleted. The Events and the log line are the exact record
of what changed and from what.

### Controller won't start

Strict YAML decode catches typos:

```text
parse /etc/buckety/buckety-controller.yaml: error unmarshalling JSON:
while decoding JSON: json: unknown field "seedBroker"
```

Means you wrote `seedBroker` instead of `seedBrokers`. Fix it.

Undefined `${VAR}` without a default also fails fast:

```text
/etc/buckety/buckety-controller.yaml: backends[1].config.accessKeyID:
undefined variable "VERSITYGW_ROOT_ACCESSKEY"
```

The Pod CrashLoopBackOff is the user-visible symptom; the log
message is the diagnostic. This path is covered by an e2e
scenario, so if the message ever stops being useful, file an
issue.

### Migration after backend rename

If you rename or replace a backend after consumers exist:

1. Existing resources keep reconciling against the old name as
   long as it's still in `buckety-controller.yaml`. Keep both
   names for a deprecation window.
2. Consumer teams update their `Buckety` resources to reference
   the new name. Since `spec.backend` is immutable, this means
   delete and recreate. Coordinate retention policy: with
   `retentionPolicy: Retain` the backing resource survives the
   recreate.
3. Once no resources reference the old name, remove it from
   config.

Auto-migration is not in v1alpha1.

## Non-goals (v1alpha1)

The full list is in [`SPEC.md`](./SPEC.md). Highlights:

- No per-consumer credential scoping, except in the `mysql`
  driver and in `kadm` with `securityProtocol`. IAM-user minting
  is v1alpha2 work.
- No access to another namespace's `Buckety` without its
  `sharedWith`, and no cluster-scoped access kind.
- No hot-reload of `buckety-controller.yaml` or its drop-ins.

## Filing issues

Issues that include the full controller log on startup, the
config file (credentials redacted), the affected resource's
`status.conditions`, and the backing-service version are
easiest to act on. The e2e suite in `examples/` is the
reproducer template — if your scenario doesn't match any of
those, that's useful information too.
