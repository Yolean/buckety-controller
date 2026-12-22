# The mail family: `mailbridge` and `sendgrid`

Companion to `SPEC.md`. `pkg/drivers/mail` is the family,
`pkg/drivers/mailbridge` and `pkg/drivers/sendgrid` its drivers
(both 0.1.0), and `examples/mailbridge/` and `examples/sendgrid/`
the e2e scenarios. The decisions taken on what the design left open
are under *Decisions*, each with how to change it.

Applications send mail through a subset of SendGrid's v3 Mail Send
API: `POST <endpoint>/v3/mail/send` with `Authorization: Bearer
<apiKey>`, send-only. A cluster offers it one of two ways, and the
choice, with the upstream behind it, is the cluster owner's:

- **SendGrid itself** (`sendgrid` driver). Workloads call SendGrid's
  API with the cluster's SendGrid key.
- **[mailbridge](https://github.com/Yolean/mailbridge)** (`mailbridge`
  driver). Workloads call a mailbridge, which speaks the same subset
  and delivers through its own upstream, an SMTP server or SendGrid,
  with a key per workload.

A site asks for outgoing mail with a `Buckety` and a
`BucketyAccess`, and uses the access Secret without knowing which of
the two its cluster has.

| Resource | Meaning |
| --- | --- |
| `Buckety` | a sender identity: `<resolved name>@<domain>` |
| `BucketyAccess` | what a workload needs to send as that sender |
| `retentionPolicy: Delete` | nothing to delete: a sender has no backend resource of its own |
| `BucketyAccess` deletion | `mailbridge`: the account is removed and the bridge refuses its key; `sendgrid`: nothing (the key is the cluster's) |

## The sender

The cluster owner's domain is the backend's: `config.domain`, a
domain the upstream is authenticated for (SPF and DKIM at the SMTP
server, or domain authentication at SendGrid). A site never names
it. The Buckety's resolved name, `spec.name` (default
`metadata.name`), is the local part:

```yaml
apiVersion: buckety.yolean.se/v1alpha1
kind: Buckety
metadata:
  name: site-mail
  namespace: shop
spec:
  backend: site-mail
```

has the sender `site-mail@example.com` on a backend with `domain:
example.com`. The resolved name is frozen in
`status.backendResourceName` like any name, so a sender does not
change under a running workload, and everything *Naming templates*
in the SPEC says applies: `spec.name: ${namespace}-${name}` for a
convention, `allowedNamePrefixes` to keep namespaces apart.

A local part is lowercase letters, digits, `-`, `_`, `+` and single
dots, not first or last, at most 64 characters (RFC 5321). A backend
may constrain local parts further with `localPart`, which takes the
string constraints of the keycloak driver's declared parameters
(`enum`, `pattern`, `minLength`, `maxLength`; [`docs/keycloak.md`](./keycloak.md),
*Declared parameters*):

```yaml
config:
  domain: example.com
  localPart:
    enum: [noreply, notifications]
```

Admission refuses a Buckety whose resolved name the rules refuse,
naming the rule.

**One sender per site, or one shared address.** The default is the
first: the local part is the Buckety's own resolved name, so the
cluster owner chooses with the naming rules alone.

- *A sender per site* (the default to aim for): give the mail
  backend `allowedNamePrefixes: [${namespace}-]`, and have sites
  write `spec.name: ${namespace}-${name}` (or a fixed
  `${namespace}-noreply`). Every site then gets an address of its
  own, `shop-noreply@example.com`, revoked and audited on its own,
  and no site can take another's: a name outside the prefix is
  refused at admission, and `adoption: Adopt` cannot cross it. (A
  prefix is a prefix: namespaces `shop` and `shop-eu` can both write
  `shop-eu-noreply`. Name namespaces so that none is another's
  prefix followed by `-`, or use a separator no namespace name
  holds: `allowedNamePrefixes: [${namespace}.]` and
  `${namespace}.noreply`.) A
  site that needs a domain of its own gets a backend of its own
  (`domain: shop.example.com`), named for the site, which only that
  namespace may use through the backend's other name rules.
- *One shared address* (`noreply@example.com` for every site): every
  site writes the same `spec.name: noreply` on a backend without a
  prefix rule. It works, and nothing is coupled at run time (see
  below), but the address is shared: a recipient, a bounce or a
  spam report cannot tell the sites apart, and a `localPart` enum
  is the only thing that keeps a site from choosing another
  site's address. Prefer it only where the sites are one product.

**Several Bucketies on one address.** Names are not unique across
namespaces, so two Bucketies can resolve to the same local part. The
`mailbridge` driver reports a sender that an account of the bridge
already lists (another Buckety's access, or a platform's static
account) as existing and not empty, so at a Buckety's first
reconcile the default `adoption: AdoptEmpty` refuses it: `Ready=False`
with reason `BackendResourceExists` (*Adoption* in the SPEC), and
`adoption: Adopt` joins the address deliberately. Two Bucketies that
reconcile for the first time before either has an access can both
be `Created`; nothing below depends on which one is.

Sharing couples nothing at run time. The sender has no state of its
own at the bridge: it exists only as the `senders` of each access's
account, and `DeleteBuckety` is a no-op. Deleting a Buckety, or one
of its accesses, removes those accesses' accounts
(`<namespace>/<access>`) and nothing else, so every other Buckety on
the address keeps sending. `examples/mailbridge/shared-sender` shows it. The `sendgrid`
driver cannot tell that a sender is in use, see below; its accesses
hold no state either.

## Parameters and access

The mail drivers take no Buckety parameters and no access
parameters: everything but the local part is the backend's. So a
Buckety on a mail backend is portable between the two drivers, and
`schema/buckety-mail.schema.json` is the family's editor schema (it
allows no parameters).

An access is `role: Writer` or `ReadWrite`, which both mean send;
`Reader` is refused at admission, since mail is send-only. An access
with `bucketySelector` is refused: a credential sends as one sender.

## Secret output

Both drivers write the same keys:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: site-mail
  namespace: shop
type: Opaque
data:
  mailbox:  <base64>    # site-mail@example.com (resource-type key): the from address
  endpoint: <base64>    # the API's base URL; the client appends /v3/mail/send
  apiKey:   <base64>    # the bearer credential
  ca.crt:   <base64>    # PEM CA of the endpoint, only when it is private
```

A workload sends `from.email` = `mailbox`, with `Authorization:
Bearer <apiKey>`, to `<endpoint>/v3/mail/send`, trusting `ca.crt`
when the Secret has one.

## `mailbridge` driver

Workloads call a mailbridge, each with a key of its own.

```yaml
backends:
- name: site-mail
  driver: mailbridge
  config:
    domain: example.com
    endpoint: https://mailbridge.mail.svc.cluster.local
    caSecretRef: {namespace: mail, name: mailbridge-ca}     # optional
    accountsSecretRef: {namespace: mail, name: mailbridge-accounts}
```

| Key | Meaning |
| --- | --- |
| `domain` | Required. The senders' domain (*The sender*). |
| `localPart` | Optional constraints on local parts (*The sender*). |
| `endpoint` | Required. The bridge's base URL as workloads reach it, `https` (the bridge takes mail over HTTPS only). Copied into access Secrets. |
| `caSecretRef` | Optional, for a bridge certificate from a private CA: the Secret with the PEM CA (key default `ca.crt`), read through the API server and cached for a minute, copied into access Secrets as `ca.crt`. |
| `accountsSecretRef` | Required. The Secret the bridge mounts its accounts file from, and its key (default `accounts.json`). |

A Secret reference is a Secret's name in the controller's namespace,
or `{namespace, name, key}`.

**Accounts.** The bridge reads its accounts from a JSON file mounted
from a Secret, and reloads it when it changes (mailbridge's SPEC,
*Accounts*):

```json
{"accounts": [
  {"id": "shop/site-mail", "sha256": "<hex SHA-256 of the apiKey>", "senders": ["site-mail@example.com"]}
]}
```

- **Grant** keeps the key in the access's Secret when it has one of
  the driver's shape (32 random bytes, base64url without padding),
  and makes a new one otherwise. It writes the entry
  `<namespace>/<access>` with the key's hash and the sender, and the
  key into the access's Secret. The key is nowhere else. `Scoped` is
  true, `status.principal` is the account id.
- **Revoke** (the access is deleted, its Buckety's name is no longer
  allowed, or a shared Buckety withdraws it) removes the entry; the
  bridge refuses the key from its next reload on. Revocation is not
  instant: the kubelet updates a mounted Secret within its sync
  period (about a minute by default), and the bridge reloads within
  its `reloadInterval` after that. The e2e saw a revoked key accepted
  for about a minute; a key that must stop at once needs the bridge's
  pods restarted, as new pods mount the Secret as it is. An access that
  resumes gets the same key back from its Secret, so deleting the
  access's Secret is how to rotate its key.
- Entries the driver did not write, a platform's static accounts,
  are kept as they are. The driver refuses to write a file the bridge
  would refuse (a duplicate id or hash, an entry without senders) and
  reports a file that does not parse, without overwriting it.
- `EnsureBuckety` checks that the accounts file parses, and creates
  the Secret, or its key, with no accounts when it is missing, so the
  bridge can start before the first grant.

**The accounts Secret is the controller's.** The driver rewrites the
key on every grant and revoke, with optimistic concurrency. Do not
also apply it from git: an apply would put back the content it
carries and drop every grant since. A platform that wants it to
exist before the controller runs creates it once, empty
(`{"accounts": []}`), with `kubectl create`, not `apply`. Mount it in
the bridge as a directory, not with `subPath`, or the kubelet never
updates it.

**RBAC.** The controller's ClusterRole already allows Secrets
everywhere, which covers the accounts Secret and the CA. A platform
that narrows the controller's Secret access keeps `get`, `update` and
`create` on the accounts Secret, and `get` on the CA's.

**A backend that changes driver.** An account can only be removed
by the `mailbridge` driver. If the backend's name is given to
another driver (say `site-mail` becomes a `sendgrid` backend) while
mailbridge accesses exist, deleting such an access blocks with
`Ready=False`, reason `BackendUnavailable`, until the driver is
restored, instead of leaving an account that still sends. Migrate
by deleting the accesses first.

The bridge's upstream, SMTP or SendGrid, is the bridge's own config
and invisible to the driver.

## `sendgrid` driver

Workloads call SendGrid directly, with the cluster's key.

```yaml
backends:
- name: site-mail
  driver: sendgrid
  config:
    domain: example.com
    region: eu          # or default
    keys:
      a: {secretRef: sendgrid-key-a}
      b: {secretRef: sendgrid-key-b}
    active: a
```

| Key | Meaning |
| --- | --- |
| `domain`, `localPart` | As for mailbridge (*The sender*). `domain` is the one authenticated at SendGrid. |
| `region` | Required. `default` (`https://api.sendgrid.com`) or `eu` (`https://api.eu.sendgrid.com`), the access Secrets' `endpoint`. |
| `keys` | Required. Slots `a` and `b`, each a Secret reference to the cluster's SendGrid key (key default `apiKey`), read through the API server and cached for a minute. |
| `active` | Required. The slot whose key every access gets. |

- `endpoint` is the region's API host and `apiKey` the active slot's
  key; there is no `ca.crt`. Grant writes nothing at SendGrid and
  revoke has nothing to delete: every access gets the same key, as
  the `s3` driver hands out its root keys. `Scoped` is false, so a
  `Writer` access surfaces `ScopingNotImplemented=True`: the key can
  send as any sender SendGrid accepts for the account, not only the
  Buckety's. The sender is what the workload is told to use, not
  what it is held to; only mailbridge holds it.
- `EnsureBuckety` checks that the active slot's key can be read, so
  a Buckety is `Ready` only when its accesses can be granted.
- The controller does not verify the key with SendGrid: SendGrid
  documents no way to check a key without sending mail. Its sandbox
  mode validates a request's shape, but the documentation does not
  say it checks the key or its scopes. The driver checks that the key
  is there and is one line.
- Two key slots keep a cluster within SendGrid's limit of 100 keys
  per account while allowing rotation.

**Rotation, first version.** The operator writes a new key into the
unused slot's Secret and changes `active` in the controller config.
The controller reads its config at startup, so it restarts. Every
access Secret of the backend is then rewritten with the new key
within one periodic re-check (`--periodic-recheck`, default 5m): the
first pass after a start over an access that was Ready is spread
over that window. The slot, never the key, is stamped on each Secret
as the annotation `buckety.yolean.se/key-slot` and on each access as
`status.principal` (`keys.a`, `keys.b`), and each access gets a
`PrincipalReplaced` Event. Workloads pick up the new key when they
restart. After a grace period, the operator deletes the old key at
SendGrid.

## E2E coverage

`test/e2e/run.sh` runs `examples/mailbridge/` with implementation
`mailbridge` (config `test/e2e/configs/mailbridge.yaml`) and
`examples/sendgrid/` with implementation `sendgrid`
(`test/e2e/configs/sendgrid.yaml`). The backing services are in
`test/e2e/backing-services/mail/`: the published mailbridge image,
with Mailpit as its SMTP upstream over STARTTLS, and certificates
from a test CA that `test/e2e/backing-services/mail-secret.sh`
makes, along with the accounts Secret and two sendgrid key slots
holding random test values. Nothing calls SendGrid.

| Scenario | Asserts |
| --- | --- |
| `mailbridge/happy-path` | The Secret's keys and values; the account's hash and sender in the accounts Secret; a Job sends through mailbridge with the key (202), is refused another from address (403), and the message reaches the SMTP upstream; deleting the access removes the account and the key is refused (401). |
| `sendgrid/happy-path` | `defaultAccess`; the Secret's keys, the region's endpoint and the active slot's key; the slot annotation and principal; `Reader` refused at admission. |
| `sendgrid/key-rotation` | Switching `active` and restarting rewrites every access Secret with the other slot's key and annotation, with `PrincipalReplaced` Events; switching back does the same. |
| `mailbridge/shared-sender` | Two Bucketies on one address: the second is refused (`BackendResourceExists`) until `adoption: Adopt`, then gets an account and a key of its own; deleting the first (provenance `Created`, `retentionPolicy: Delete`) removes only its account, its key is refused, and the second still sends. |
| `<driver>/backend-stickiness` | The shared body in `test/e2e/lib.sh`. For `mailbridge` the implicit access holds an account, so its revoke blocks the deletion while the backend is missing, and the account goes once the backend is back. |
| `<driver>/driver-version` | The shared body: a patch image auto-applies, a major image pauses with `DriverVersionIncompatible`. |
| `<driver>/misconfigured-startup` | The shared body, with each driver's broken configs and the message each must log. |

The SPEC's other scenarios (parameter mutation, secret conflict,
scaled to zero, and the rest) are not yet written for the mail
drivers (*Decisions*, 8).

## Decisions

Taken on the questions the design left open, and implemented as
written above. Each says how to change it.

1. **The sender: the backend's domain, the Buckety's resolved name
   as the local part.** The domain is the cluster owner's, so it is
   backend config; the local part is the Buckety's, so it is the one
   name every Buckety already has, with naming templates,
   `allowedNamePrefixes` and admission for free, and frozen once
   resolved. Constraints beyond the syntax use the keycloak driver's
   declared-parameter vocabulary (`localPart`). *To change:* a
   driver-known parameter (say `localPart`) instead of `spec.name`
   would let a sender change under a Buckety; it would go in
   `pkg/drivers/mail` (`ValidateParameters`, `Sender.Mailbox`) and the
   family schema, as a minor driver bump.
2. **`mailbox` is always one address.** A Buckety never gets a whole
   domain as its sender, though mailbridge's accounts can hold one.
   *To change:* a backend option for domain senders, in
   `Sender.Mailbox` and the mailbridge account's `senders`.
3. **Roles: Writer and ReadWrite send, Reader is refused.**
   `ReadWrite` is the CRD's default, so a plain access works. *To
   change:* `mail.ValidateAccess`.
4. **mailbridge account ids are `<namespace>/<access>`**, which is
   what the bridge logs and labels metrics with. *To change:*
   `accountID` in `pkg/drivers/mailbridge/driver.go`; existing
   entries would then be orphaned, so it is a major driver bump.
5. **mailbridge keys are reused from the access's Secret**, and a
   revoked account comes back with that key (the driver reports
   `RestoresFromSecret`), as the mysql driver reuses its passwords.
   *To change:* minting on every revoke would mean returning false
   from `RestoresFromSecret`; the reconciler then deletes the Secret
   with the revocation.
6. **The accounts Secret is created when missing**, labelled
   `app.kubernetes.io/managed-by: buckety-controller`, so a platform
   needs no step that would later fight the controller (an apply).
   *To change:* `registry.SecretUpdater` in `cmd/buckety/main.go`
   creates; refusing instead would be a mutate that errors on empty
   data.
7. **The sendgrid slot is an annotation on the Secret**, not a
   Secret key, so the keys stay the family's four; the reconciler
   owns annotations under `buckety.yolean.se/` on the Secrets it
   mints (`GrantResult.SecretAnnotations`). *To change:* the
   annotation name is `sendgrid.AnnotationKeySlot`.
8. **E2E: the contract's scenarios first.** `mailbridge/happy-path`
   (grant, send, sender refusal, revoke), `mailbridge/shared-sender`,
   the sendgrid happy path and rotation, and the shared bodies
   (backend stickiness, driver version, misconfigured startup) run;
   the SPEC's other scenarios for these drivers are follow-ups.
   *To change:* add `examples/<driver>/<scenario>/`.
9. **Secret references are a name or `{namespace, name, key}`**, the
   name meaning the controller's namespace, so that the SPEC's
   `{secretRef: sendgrid-key-a}` reads as written and a bridge's CA
   can stay in the bridge's namespace. *To change:*
   `mail.SecretRef`.
10. **A sender per site is the default to aim for; one shared
   address is allowed, and joined with `adoption: Adopt`.** Nothing
   in the drivers picks one: the local part is the resolved name, so
   `allowedNamePrefixes: [${namespace}-]` and `spec.name:
   ${namespace}-noreply` give each site its own address that no other
   site can take, and a site-specific domain is a backend of its own.
   A shared address couples no lifecycle (deleting one Buckety
   removes only its accesses' accounts), but recipients cannot tell
   the sites apart. Requiring `Adopt` to join makes sharing a
   decision written in each later Buckety. *To change:* to share
   without `Adopt`, `mailbridge`'s `InspectBuckety` would report
   `Empty: true` for a sender held only by other Bucketies' accounts
   (ids of the form `<namespace>/<access>`); to forbid sharing, a
   backend option would refuse a sender another account lists, in
   `GrantAccess`.
11. **An access whose backend now runs another driver blocks its
   deletion** while its principal is revocable, as when the backend
   is missing; the other driver is never asked to revoke. *To
   change:* the deletion path in
   `pkg/controller/bucketyaccess/reconciler.go`.
