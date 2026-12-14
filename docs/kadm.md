# The `kadm` driver

Companion to `SPEC.md` for the Kafka-protocol driver (v0.2). The
SPEC has the contract; this page has the security model and the
setup.

| Resource | On the broker |
| --- | --- |
| `Buckety` | a topic, with partitions, replication factor and `config.*` topic configs |
| `BucketyAccess` | without `securityProtocol`: nothing (every access gets the same connection details); with it: a SCRAM-SHA-512 user of its own and ALLOW ACLs by role |
| `retentionPolicy: Delete` | the topic is deleted (adopted topics are retained, as for every driver) |
| `BucketyAccess` deletion | with `securityProtocol`: the user's ACLs and SCRAM credential are deleted, under every retention policy |

CI tests per-access credentials against Apache Kafka 4.4 with
`StandardAuthorizer`, once over SASL_SSL and once over
SASL_PLAINTEXT (`test/integration/kafka.sh`, which runs
`pkg/drivers/kadm/integration_test.go` against a broker in Docker),
and the topic lifecycle end to end against Redpanda.

## Backend config

| Key | Meaning |
| --- | --- |
| `seedBrokers` | Required. `host:port` list the controller connects to. |
| `clientID` | Kafka client id of the controller. |
| `admin.securityProtocol` | The controller's own connection: `PLAINTEXT` (the default without `admin`), `SSL`, `SASL_PLAINTEXT` or `SASL_SSL`. |
| `admin.username`, `admin.password` | The controller's SCRAM-SHA-512 credential, required with the SASL protocols. `${VAR}` is substituted from the controller's environment, so the password can come from a Secret. With `securityProtocol` set the username must not contain a dot, so that no access can be named like it. |
| `securityProtocol` | `SASL_SSL` or `SASL_PLAINTEXT` turns on per-access credentials and is written into every access Secret. Omitted: the v0.1 behaviour. It requires a SASL `admin.securityProtocol` (without one the controller would be `User:ANONYMOUS`, which would have to be a super user that every client of the listener could act as), and `SASL_SSL` requires `admin.securityProtocol: SASL_SSL`, since minted credentials travel on the admin connection. |
| `clientBootstrap` | The `bootstrap` written into access Secrets, a comma-separated `host:port` list. Defaults to `seedBrokers`. Set it when clients use another listener than the controller. |
| `caSecret.namespace`, `caSecret.name`, `caSecret.key` | A Secret holding the PEM CA of the brokers' certificates (`key` defaults to `ca.crt`). The controller verifies its TLS admin connection against it and copies its certificates (nothing else) into access Secrets as `ca.crt` under `SASL_SSL`. Without it, TLS uses the system roots and Secrets carry no `ca.crt`. |
| `allowedNamePrefixes` | Not a driver key: set on the backend entry, next to `config`. See *Name prefixes*. |

The CA is read through the API server (the controller can read
Secrets in every namespace) and cached for a minute, so a renewed
CA reaches new grants and connections within a minute; Secrets
already minted get it on their next reconcile. A failed re-read
keeps the CA read before.

SASL_SSL with a CA from cert-manager:

```yaml
backends:
- name: cluster-kafka
  driver: kadm
  allowedNamePrefixes:
  - ${namespace}.
  config:
    seedBrokers:
    - kafka-0.kafka.kafka.svc.cluster.local:9095
    clientID: buckety-controller
    clientBootstrap: bootstrap.kafka.svc.cluster.local:9095
    securityProtocol: SASL_SSL
    caSecret:
      namespace: kafka
      name: kafka-broker-tls
    admin:
      securityProtocol: SASL_SSL
      username: buckety-controller
      password: ${KAFKA_ADMIN_PASSWORD}
```

SASL_PLAINTEXT on a development cluster:

```yaml
backends:
- name: dev-kafka
  driver: kadm
  allowedNamePrefixes:
  - ${namespace}.
  config:
    seedBrokers:
    - bootstrap.kafka.svc.cluster.local:9094
    securityProtocol: SASL_PLAINTEXT
    admin:
      securityProtocol: SASL_PLAINTEXT
      username: buckety-controller
      password: ${KAFKA_ADMIN_PASSWORD}
```

`KAFKA_ADMIN_PASSWORD` comes into the controller's environment from
a Secret, e.g. with a kustomize patch of the Deployment:

```yaml
env:
- name: KAFKA_ADMIN_PASSWORD
  valueFrom:
    secretKeyRef:
      name: buckety-kafka-admin
      key: password
```

## The broker

Per-access credentials need, on the listener clients use:

- SCRAM-SHA-512 enabled (`sasl.enabled.mechanisms`), with a JAAS
  entry for `ScramLoginModule`;
- an authorizer (`StandardAuthorizer` under KRaft) and
  `allow.everyone.if.no.acl.found=false` (the default);
- `super.users` including `User:buckety-controller`, or the
  controller's ACLs below.

A short `connections.max.reauth.ms` makes a revoked or rotated
credential end the connections that use it at the next
reauthentication; without it they last until they close.

### The controller's credential

The controller manages topics, users and ACLs, so it is a super
user on the broker, and its credential is the one secret that
cannot be minted by the controller itself. Create it from inside a
broker over a listener on localhost, so the password never crosses
the network:

```sh
kubectl -n kafka exec -i kafka-0 -- bash -c \
  '/opt/kafka/bin/kafka-configs.sh --bootstrap-server localhost:9092 --alter \
     --entity-type users --entity-name buckety-controller \
     --add-config "SCRAM-SHA-512=[iterations=8192,password=$(cat)]"' \
  < password-file
```

with the same password in the Secret behind `admin.password`
(without a trailing newline). `localhost:9092` stands for whichever
listener the broker has that needs no credential and is not
reachable from outside the Pod; a broker without one can take the
credential at format time (`kafka-storage.sh format
--add-scram`).

`super.users` is the tested setup. ACLs instead would not make the
controller less powerful: managing SCRAM credentials and ACLs takes
`ALTER` on the cluster, with which it can grant itself anything.

## Per-access credentials

Each `BucketyAccess` gets the user `<namespace>.<accessName>`
(principal `User:<namespace>.<accessName>`, written to
`status.principal`). A namespace is a DNS label, without dots, so
no two namespaces can name the same user. Its ACLs, all ALLOW for
any host:

| Role | Topic (literal) | Consumer groups (prefixed `consumerGroupPrefix`) |
| --- | --- | --- |
| `Reader` | READ, DESCRIBE, DESCRIBE_CONFIGS | READ |
| `Writer` | WRITE, DESCRIBE, DESCRIBE_CONFIGS | READ, if `consumerGroupPrefix` is set |
| `ReadWrite` | READ, WRITE, DESCRIBE, DESCRIBE_CONFIGS | READ |

Every reconcile corrects the principal's ALLOW ACLs to exactly this
set: missing ones are created and any other ALLOW of the principal
is deleted, including ones added by hand. DENY ACLs are left alone,
so an operator can quarantine an access (revocation deletes them
too). A deleted credential is created again with the password in
the Secret. A SCRAM user of the same name made by something else is
taken over: its password is replaced and its ACLs aligned.

Per-access credentials isolate namespaces only together with
*Name prefixes* below: without `allowedNamePrefixes`, a namespace
could name, and with adoption claim, another namespace's topic. A
backend with `securityProtocol` therefore must set
`allowedNamePrefixes`; the controller refuses to start without it.

**Idempotent producers** need nothing more: `enable.idempotence`,
the default of the Java client and franz-go, takes
`IDEMPOTENT_WRITE` on the cluster or, since Kafka 3.0 (KIP-679),
`WRITE` on a topic. The broker checks the cluster grant first and
denies it silently, so every idempotent producer's start counts in
the authorizer's denied-request rate, which is therefore not a
signal of misuse on its own. A principal with `WRITE` on no topic
(a `Reader`) that starts an idempotent producer is refused with
`CLUSTER_AUTHORIZATION_FAILED`. Transactional producers would need
`WRITE` on a transactional id, which is not granted.

**Accesses with `bucketySelector`** (SPEC.md, *Sharing across
namespaces*) are one user, `<namespace>.<accessName>`, holding the
role's topic ACLs above on every topic in `status.grants`, all
literal, and the group grant once. Each pass aligns them to the
current grants, so a topic whose Buckety stops sharing, loses its
label or is deleted loses its ACLs at the next pass while the
others and the credential stay; with no grants the user holds no
topic ACL and still logs in. Two Bucketies on one topic give one
set of ACLs. The Secret is the table below without `topic`.

**consumerGroupPrefix** is the one access parameter. It must start
with the access's namespace and a dot (`shop.orders-reader`), so
one namespace's groups never overlap another's; `Reader` and
`ReadWrite` need one. For a `Writer` it is optional and grants the
same group READ: a producer that coordinates through group
membership (leader election, work assignment) needs it, while
without topic READ it still cannot consume or commit offsets for
the topic. A client that commits offsets uses group ids starting
with it.

```yaml
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: orders-reader
  namespace: shop
spec:
  bucketyRef:
    name: orders
  role: Reader
  credentialsSecretName: orders-topic
  parameters:
    consumerGroupPrefix: shop.orders-reader
```

`defaultAccess` carries no parameters (not yet supported; planned
as a follow-up), so on a backend with `securityProtocol` only
`defaultAccess: {role: Writer}` is accepted, without a group grant;
Readers are explicit `BucketyAccess` objects.

**The password** is 32 characters of `A-Za-z0-9-._~`, generated at
the first grant and read back from the Secret on every later one,
so reconciles and controller restarts never change a running
client's credential. A password written into the Secret (16 to 128
characters of the same alphabet) is applied to the broker, and
deleting the Secret rotates it.

**Revocation.** Deleting a `BucketyAccess` deletes its ACLs and its
SCRAM credential before its finalizer is released; the Secret goes
with it (owner reference). Connections already authenticated lose
their grants at once and are closed at their next reauthentication.
`RevokeAccess` refuses any principal that is not
`User:<dns-label>.<name>` and the controller's own user, so a
tampered `status.principal` cannot name `buckety-controller`. It
can still name another access's user: as for mysql, whoever can
write `BucketyAccess` status (by RBAC, only the controller) is
trusted within the per-access users.

## The access Secret

| Key | Value |
| --- | --- |
| `bootstrap` | `clientBootstrap`, else `seedBrokers` joined with commas |
| `topic` | the topic name (not with `bucketySelector`) |
| `username` | `<namespace>.<accessName>` |
| `password` | the SCRAM password |
| `mechanism` | `SCRAM-SHA-512` |
| `securityProtocol` | `SASL_SSL` or `SASL_PLAINTEXT` |
| `ca.crt` | with `SASL_SSL` and a `caSecret`: the PEM CA |

Without `securityProtocol` the Secret has only `bootstrap` and
`topic`, as in v0.1.

## Name prefixes

ACLs scoped to a topic isolate nothing if a namespace can name any
topic: `spec.name` is a template, and with `adoption: Adopt` a
Buckety can claim an existing topic and grant itself access. A
backend's `allowedNamePrefixes` closes that:

```yaml
- name: cluster-kafka
  driver: kadm
  allowedNamePrefixes:
  - ${namespace}.
```

A Buckety on it must resolve to a name starting with one of the
prefixes (`${namespace}` and `${backend.X}` are substituted), or
with one listed in its Namespace's annotation
`buckety.yolean.se/allowed-name-prefixes` (comma-separated), for
topics that do not follow the convention. Namespaced roles cannot
edit Namespace annotations, so the cluster operator owns both.
`allowedNamePrefixes: []` allows only annotated prefixes; without
the key, names are unrestricted, which a backend with
`securityProtocol` refuses at startup.

The webhook rejects a name outside the prefixes. The reconciler
checks every pass, since an annotation can be withdrawn: the
Buckety gets `NameNotAllowed=True` and `Ready=False`, its topic is
kept but no longer reconciled, `retentionPolicy: Delete` retains it,
and its accesses' principals are revoked (the Secrets stay, and the
same credentials work again once the name is allowed).

## Compatibility with v0.1

A backend without `securityProtocol` and `admin` behaves as v0.1:
plaintext admin connection, `bootstrap` and `topic` in every
Secret, `status.principal: kadm-root`.

Turning on `securityProtocol` for a backend with existing accesses
mints a credential for each valid access on its next reconcile and
adds the keys to its Secret. Before that:

1. give every `Reader` and `ReadWrite` access a
   `consumerGroupPrefix` (an access without `role` is `ReadWrite`):
   without one it turns `Ready=False InvalidParameters`, is not
   granted, and its Secret keeps only `bootstrap` and `topic`;
2. set every `defaultAccess` to `role: Writer`, or replace it with
   explicit accesses, since it carries no parameters;
3. set `allowedNamePrefixes`, and annotate the Namespaces whose
   existing topics are outside the prefixes;
4. move clients to the new keys before their listener requires
   SASL.
