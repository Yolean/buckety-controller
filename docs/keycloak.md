# The `keycloak` driver (design, not implemented)

Companion to `SPEC.md`. This page is a design: no code implements
it yet, and nothing here is part of the v1alpha1 contract until the
driver ships. Decisions recorded here are the maintainer's; what is
still undecided is under *Open questions*.

A `Buckety` on a keycloak backend is a Keycloak realm, built from
JSON snippets the platform provides. A `BucketyAccess` reads the
credentials of a confidential client the snippets define.

| Resource | In Keycloak |
| --- | --- |
| `Buckety` | a realm, created from realm snippets, then completed with feature snippets by partial import |
| `BucketyAccess` | the secret of a confidential client the snippets define (one mode today, see *Access*) |
| `retentionPolicy: Delete` | the realm is deleted (adopted realms are retained, as for every driver) |
| `BucketyAccess` deletion | nothing in Keycloak: revoke is a no-op for the client mode |

Two parts of the design are not specific to Keycloak and are written
so that they can move into `SPEC.md` when a second driver needs
them: *Snippet templates*, which any driver that reads JSON
snippets can use, and *Secrets in and out*, which holds for every
driver.

## Snippet templates

A snippet is a JSON document in a ConfigMap the platform owns (see
*The snippets ConfigMap*). Snippet templates are how a snippet
takes values from the Buckety that selects it, without letting the
Buckety author supply JSON.

**Snippets are valid JSON before replacement.** Placeholders live
inside JSON strings, so a snippet parses as stored, and a JSON
editor or linter works on it unchanged. Replacement runs on the
parsed document, never on its text: a value cannot close a string
or inject structure, whatever characters it holds. Only values, or
parts of string values, are replaced; object keys never are, and an
unescaped `${` in a key is an error. A snippet with duplicate keys
in one object is refused, since JSON leaves their meaning open.

**Grammar.** The naming-template grammar (*Naming templates* in the
SPEC, `pkg/template`), with one variable added, one removed, and
`${name}` meaning the resolved name:

| Placeholder | Value |
| --- | --- |
| `${name}` | the resolved backend resource name, `status.backendResourceName` (for keycloak: the realm name) |
| `${namespace}` | `metadata.namespace` of the Buckety |
| `${backend.X}` | `defaults.X` of the backend entry, as in naming templates |
| `${parameters['key']}` | the Buckety's effective parameter `key` (backend defaults merged under `spec.parameters`), for keys the backend declares (see below) |

`${name}` is the resolved name, not `metadata.name`: the two are
equal when `spec.name` is omitted, and when they differ the backend
only knows the resolved one. It replaces the ad hoc tokens that
older realm templates used for the realm name (a placeholder string
that a script replaced before import). `${label[...]}` is not
offered, for the reason *Parameter templates* in the SPEC gives: snippets are
rendered again on later passes (a missing feature, a recreated
realm), and a label edit would render a different value each time.
The bracket form `parameters['key']` matches `label['key']` and
allows any key the API allows, dots included.

Resolution is single pass: substituted values are not scanned
again. `$$` is a literal `$`, as in naming templates and y-cluster
envsubst, so a literal `${` is written `$${`. Every other `$` is
literal. This matters for Keycloak, whose own realm JSON uses
`${...}` for message keys (`"name": "${client_account}"`) and vault
references (`${vault.smtp_password}`): in a snippet they are
written `$${client_account}` and `$${vault.smtp_password}`. An
unescaped one is an unknown placeholder, which fails rendering, so
a missed escape shows at first use instead of reaching Keycloak.

**Typing.** A JSON string whose whole value is exactly one
placeholder, `"${parameters['passwordMinLength']}"` and nothing
else, is replaced by the parameter's typed JSON value: a string,
an integer, a number or a boolean, per its declared type (below).
`${name}`, `${namespace}` and `${backend.X}` are strings. A
placeholder inside a longer string is interpolated as text into
that string: `"length(${parameters['passwordMinLength']}) and
digits(1)"` renders `"length(12) and digits(1)"`. The text of a
typed value is the parameter value as written (validated below),
so `12` interpolates as `12` and `true` as `true`.

Arrays and objects are not parameter types. A structured value
would let the Buckety author supply JSON (a client, a redirect URI
list pointing anywhere), which is what snippets exist to prevent,
and validating it would need a schema per parameter. Choices of
structure are made by selecting snippets; see *Open questions* for
lists of strings.

**Declared parameters.** The backend declares which Buckety
parameters snippets may use, each with a type and constraints, in
the driver's `snippets.parameters` block:

```yaml
snippets:
  configMap: realm-snippets
  parameters:
    passwordMinLength:
      type: integer
      minimum: 8
      maximum: 128
    loginTheme:
      type: string
      enum: [keycloak, site]
    displayName:
      type: string
      maxLength: 64
      pattern: '^[^<>]*$'
    registrationAllowed:
      type: boolean
```

Buckety parameter values are strings in the API
(`map[string]string`). Each type defines which strings it accepts
and the JSON value they render:

| `type` | Accepted string | JSON value | Constraints |
| --- | --- | --- | --- |
| `string` | any | the string | `enum`, `pattern`, `minLength`, `maxLength` |
| `integer` | `-?(0\|[1-9][0-9]*)`, within a signed 64-bit integer | that number | `enum`, `minimum`, `maximum` |
| `number` | the JSON number grammar, finite as a 64-bit float | that number, written as given (no reformatting) | `minimum`, `maximum` |
| `boolean` | `true` or `false` exactly | `true` or `false` | none |

`pattern` is RE2 syntax, unanchored as in JSON Schema: anchor it
with `^` and `$`. `minLength` and `maxLength` count Unicode code
points. `enum` lists strings and compares the value as written.
Leading `+`, leading zeros, `0x`, `NaN`, `Infinity` and surrounding
whitespace are refused for the numeric types, so one value has one
spelling.

**Validation.** Admission rejects a parameter key that is neither
one of the driver's own keys nor declared, and a declared value its
type or constraints refuse; the error names the key. Backend
`parameters:` defaults for declared keys are validated against the
declaration at startup. A placeholder that names something
unknown (an undeclared parameter, a missing backend default, any
other expression), or a declared parameter with no value, fails
rendering: the Buckety turns `Ready=False` with reason
`SnippetError` and a message naming the ConfigMap, the key, the
JSON path (`base.json: $.clients[2].redirectUris[0]`) and the
placeholder. Nothing is sent to the backend from a snippet that
did not render. Admission does not read the ConfigMap: a Buckety
applied together with the ConfigMap it uses must not be refused for
the order the two arrive in, so snippet rendering is the
reconciler's check.

## Backend config

```yaml
backends:
- name: site-realms
  driver: keycloak
  allowedNamePrefixes:
  - ${namespace}-
  parameters:
    realm: base.json
  config:
    url: https://keycloak.keycloak.svc.cluster.local:8443
    clientId: ${KEYCLOAK_BUCKETY_CLIENT_ID}
    clientSecret: ${KEYCLOAK_BUCKETY_CLIENT_SECRET}
    caSecret:
      namespace: keycloak
      name: keycloak-tls
    snippets:
      configMap: realm-snippets
      parameters:
        passwordMinLength:
          type: integer
          minimum: 8
          maximum: 128
```

| Key | Meaning |
| --- | --- |
| `url` | Required. Base URL of Keycloak, the admin API's and the token endpoint's. |
| `clientId`, `clientSecret` | Required. The controller's client in the master realm (see *The controller's Keycloak credentials*). `${VAR}` is substituted from the controller's environment, as for the mysql driver's `adminPassword`. |
| `caSecret.namespace`, `caSecret.name`, `caSecret.key` | A Secret holding the PEM CA of Keycloak's certificate (`key` defaults to `ca.crt`), read and cached as the kadm driver reads its `caSecret`. The controller verifies its connection against it and copies its certificates into access Secrets as `ca.crt`. Without it, TLS uses the system roots and Secrets carry no `ca.crt`. |
| `snippets.configMap` | Required. Name of the snippets ConfigMap in the controller's namespace. |
| `snippets.parameters` | The declared Buckety parameters snippets may use, see *Snippet templates*. |

## The snippets ConfigMap

Snippets come from one ConfigMap per backend, in the controller's
own namespace, named by `snippets.configMap`. Each key holds one
snippet. The controller does not mount it: it reads it through the
API server, with RBAC on that ConfigMap alone:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: buckety-controller-realm-snippets
  namespace: buckety
rules:
- apiGroups: [""]
  resources: [configmaps]
  resourceNames: [realm-snippets]
  verbs: [get]
```

Two properties follow. Templates change without a controller
restart: the driver reads the ConfigMap when it renders and caches
it for a minute, as the kadm driver caches its CA. And tenants
choose among snippets, never write them: the ConfigMap is in the
controller's namespace, which tenants cannot write, and a Buckety
names keys only. A Buckety can therefore not supply realm JSON,
only select platform JSON and fill the typed values the platform
declared.

A `get` is enough while nothing needs to react to a ConfigMap change
at once. If it should (a Buckety waiting on a key that was missing
otherwise retries on its backoff), the driver watches the one
object, adding `list` and `watch` to the Role: a list or watch is
authorized by `resourceNames` only when it carries the field
selector `metadata.name=<name>`, which the watch uses.

A missing ConfigMap or key, a snippet that is not a JSON object, or
one that does not render, is `Ready=False` with reason
`SnippetError`. Realms that exist are unaffected: the data path
never reads snippets.

The ConfigMap is limited to 1 MiB in total, like every object.

## Buckety parameters

| Parameter | Semantics |
| --- | --- |
| `realm` | Required. Comma-separated ConfigMap keys of the realm snippets, merged in order into the realm's representation at creation. |
| `features` | Comma-separated ConfigMap keys of feature snippets, each imported in order by partial import. |
| declared keys | Values for snippet placeholders, see *Snippet templates*. |

```yaml
apiVersion: buckety.yolean.se/v1alpha1
kind: Buckety
metadata:
  name: shop
  namespace: tenant1
spec:
  backend: site-realms
  name: ${namespace}-${name}
  parameters:
    realm: base.json,secure.json
    features: 20-oauth2.json,99-support-group.json
    passwordMinLength: "12"
```

Lists take no whitespace, no empty entries and no duplicates;
ConfigMap keys cannot contain a comma, so the split is
unambiguous. `realm` is usually a backend parameter default, so
that tenants only add what differs.

**Realm snippets merge at the top level only.** Starting from an
empty object, each snippet in order is merged into the result, key
by key at its top level:

- a key the result does not have is added with the snippet's value;
- when the result's value and the snippet's value are both arrays,
  the snippet's elements are appended to the result's;
- any other value replaces the result's, whatever the two types
  are. A nested object is replaced whole, never merged: a later
  `attributes`, `smtpServer` or `browserSecurityHeaders` object
  drops every key the earlier one had and the later one lacks. An
  array replaces a non-array and the reverse, and `null` replaces
  too.

Appended arrays are not de-duplicated: two snippets that both
define client `app` send it twice, and Keycloak refuses the realm.
Each snippet is rendered before it is merged, so errors name the
snippet. This is the rule realm-provisioning scripts already use,
so a site's existing realm templates keep their meaning when split
into snippets.

The driver sets the result's `realm` to the resolved name. A
snippet may write `"realm": "${name}"` or leave it out; a merged
value that differs from the resolved name is a `SnippetError`,
which catches templates still carrying a fixed realm name. The
driver adds nothing else: a realm is enabled when a snippet says
`"enabled": true`, since drivers have no internal defaults.

**Feature snippets** are partial import requests
(`PartialImportRepresentation`): top-level keys among `users`,
`groups`, `clients`, `roles` and `identityProviders`, which are
what partial import covers. The driver sets `ifResourceExists:
SKIP`; a snippet that sets it, or has another top-level key, is a
`SnippetError`. Features are not merged with each other: each is
its own import, in the order listed, so a feature may use roles or
clients an earlier one added. Client scopes, authentication flows,
required actions, components and realm attributes are outside
partial import; they belong in realm snippets.

Snippets carry no secrets. A confidential client defined without
`secret` gets one generated by Keycloak, per realm; a literal
secret in a snippet would be the same in every realm and readable
by whoever reads the ConfigMap.

## EnsureBuckety

**A new realm.** The driver renders and merges the realm snippets
and creates the realm (`POST /admin/realms`). It then imports each
feature (`POST /admin/realms/<realm>/partialImport`). A conflict
on create (a realm made between the inspection and the create) is
taken as existing, which is the SPEC's create-conflict race.

**An existing realm only gets what is missing.** For each feature,
the driver lists what it defines (clients by `clientId`, groups by
name, realm and client roles by name, identity providers by alias,
users by username) and imports the feature when one of them is
missing, with `SKIP` for the ones present. A steady-state pass
therefore writes nothing to Keycloak. Each import into a realm that
existed before the pass is reported through `OnChange` (reason
`FeatureImported`, parameter `features`, the key as new value), as
the kadm driver reports partition increases.

This makes a half-finished create repair itself. Provenance is
stamped before the first `EnsureBuckety` (see *Adoption* in the
SPEC), so when the realm was created and a feature import failed,
the retry finds the realm, sees the feature's resources missing,
and imports them. Likewise a client deleted by a realm admin
returns on the next pass, with a new secret; a feature resource is
retired by removing its key from `features` first. Removing a key
removes nothing from the realm, as for `config.*` keys (*Parameters*
in the SPEC): admission allows it with a warning.

A realm deleted out of band is created again from the snippets, as
other drivers recreate a deleted topic or bucket; its users went
with it.

**Templates changed after a realm exists are not applied.** Realm
snippets apply only at creation, and features only add what is
missing, so an edited snippet, a changed `realm` list or a changed
declared parameter does not change an existing realm. The driver
reports the difference instead of fixing it: it renders the realm
snippets as they are now and compares every top-level key whose
merged value is a string, number or boolean with the realm's
representation (`GET /admin/realms/<realm>`). A difference sets the
condition `SnippetDrift=True` with a message naming the keys. It is
a report, not a failure: `Ready` is unaffected, and a realm admin's
deliberate change shows the same way. Nested objects and arrays are
not compared, since Keycloak fills in defaults and reorders them,
and a resource that a feature import skipped is not compared with
its snippet. Admission accepts such updates with a warning that
they apply at creation only. Comparing a Buckety with a realm it
adopted is how a migration is checked (see *Inspection and
adoption*).

**Ordering against other Bucketies is not the controller's job.**
A realm may depend on another Buckety, such as a topic its event
listener writes to. The controller does not model such
dependencies: deployment tooling applies the realm's Buckety after
the other one is `Ready` (`kubectl wait --for=condition=Ready
buckety/<name>`). Applied earlier, `EnsureBuckety` may fail where
Keycloak refuses the realm or a feature, and the controller backs
off and retries until it succeeds.

**Names.** A realm name is letters, digits, `-`, `_` and `.`,
starting with a letter or digit, at most 255 characters; `master`
is refused. `allowedNamePrefixes` applies as for every driver.

**Driver interface.** The design needs, beyond the interface
today: a ConfigMap reader handed to the driver at startup, like
`UseSecretReader`; a typed error for `SnippetError`, so it gets its
own reason rather than `EnsureFailed`; and a way to report
`SnippetDrift` without `ErrParameterDrift`, which sets `Ready=False`
and pauses reconciliation. Drift in a realm template must not take
every realm out of `Ready` when the platform edits a snippet.

## Inspection and adoption

`InspectBuckety` reports whether the realm exists
(`GET /admin/realms/<realm>`). Whether a realm holds content cannot
be answered cheaply, because a realm's configuration and its
content (users, sessions, linked identities) are not separable
without a reference to compare with. An existing realm therefore
reports `Empty=false` unless the driver can verify it is empty, and
this design verifies nothing: under the default `AdoptEmpty` an
existing realm is refused with `BackendResourceExists`.

Adoption follows *Adoption* in the SPEC unchanged. This is the
migration path for realms made by earlier scripts: a Buckety with
`spec.adoption: Adopt`, the realm's name, and the snippets the
realm was made from. It is stamped `Adopted`, so it is never
deleted by the controller; features it lacks are imported; and
`SnippetDrift` shows where the realm differs from what the snippets
would make today. The controller's client needs roles on such a
realm before any of this works (see *The controller's Keycloak
credentials*).

## Deletion

`DeleteBuckety` deletes the realm (`DELETE
/admin/realms/<realm>`), with its users, clients and sessions, and
is idempotent on NotFound. It runs only with `retentionPolicy:
Delete` (the default is `Retain`) and only for `provenance=Created`.
Keycloak deletes a realm in one call, so there are no slices.

## Access

The first access mode reads the credentials of a confidential
client that the snippets define. The access parameter `clientId`
selects it and names the client:

```yaml
apiVersion: buckety.yolean.se/v1alpha1
kind: BucketyAccess
metadata:
  name: shop-openid
  namespace: tenant1
spec:
  bucketyRef:
    name: shop
  credentialsSecretName: shop-openid
  parameters:
    clientId: ${name}-openid
```

`clientId` resolves with the snippet variables of the Buckety
(*Snippet templates*), so `${name}` is the realm name and the
access can repeat the expression the snippet uses. The resolved
value must be the `clientId` of a client in the Buckety's rendered
realm or feature snippets, so an access cannot read a client a
realm admin added by hand; and Keycloak must report it
confidential (not public, not bearer-only). Otherwise the access
is `Ready=False` with reason `GrantFailed`, naming the client.

`GrantAccess` reads the client's current secret on every pass
(`GET /admin/realms/<realm>/clients/<id>/client-secret`), so a
secret regenerated in Keycloak reaches the Secret on the next
reconcile. The secret belongs to the client, not the access: every
access naming the same client gets the same one, `Scoped` is
false, `status.principal` is `<realm>/<clientId>`, and
`RevokeAccess` is a no-op. Per the SPEC, a `Reader` or `Writer`
role then surfaces `ScopingNotImplemented`. `defaultAccess` carries
no parameters, so its implicit access has no `clientId` and fails:
a realm's access is an explicit `BucketyAccess`.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: shop-openid
  namespace: tenant1
type: Opaque
data:
  realm:        <base64>    # tenant1-shop (resource-type key)
  issuer:       <base64>    # https://login.example.com/realms/tenant1-shop
  clientId:     <base64>    # tenant1-shop-openid
  clientSecret: <base64>
  ca.crt:       <base64>    # PEM CA, only with caSecret (a private CA)
```

`issuer` is the `issuer` of the realm's OpenID discovery document
(`/realms/<realm>/.well-known/openid-configuration`), which is what
Keycloak writes into tokens given its hostname configuration.

**A later mode, not designed in detail.** A `service-account` mode
would create a client per access in the realm, with a service
account and realm-management roles chosen by `spec.role`, so that
each workload holds a credential of its own with only the
permissions it needs. That mode is scoped and revocable: revoke
deletes the client. It is selected by an access parameter of its
own; an access sets that or `clientId`, never both.

## The controller's Keycloak credentials

The controller authenticates as a dedicated client in the master
realm, confidential, with a service account (client credentials
grant) whose only role is the master realm's `create-realm`. Not a
bootstrap admin user: a user's password is meant for people, and
an admin user holds every realm. Its id and secret reach the
controller like the mysql driver's `adminPassword`: substituted
from the environment at startup, the environment populated from a
Secret. Creating that client is the platform's step, outside the
controller.

Keycloak gives the creator of a realm the roles of the new realm's
`<realm>-realm` client in the master realm, which is what lets a
`create-realm`-only account manage the realms it made and no
others. To be verified before implementation:

- that Keycloak does this for a service account as it does for a
  user;
- which of those roles the driver needs (partial import, reading a
  client secret, deleting a realm), so that the grants for adopted
  realms can be listed;
- that adopted realms, which the controller did not create, work
  once the service account is given explicit roles on their
  `<realm>-realm` client;
- that a confidential client imported without `secret`, by realm
  create and by partial import, gets a generated one;
- what partial import covers on the Keycloak versions supported.

## Secrets in and out

This holds for every driver. buckety-controller's only secret
interface is Kubernetes Secrets:

- **In.** Backend credentials (this driver's client secret, the
  mysql `adminPassword`, the kadm admin password, the s3 keys)
  reach the controller as environment variables from Secrets,
  substituted into its config at startup. Material that changes
  without a restart (a CA) is read from a Secret through the API
  server.
- **Out.** Minted credentials are Secrets, as today.

The controller ships no client for a secret store. A cluster that
keeps credentials in a vault uses External Secrets Operator
declarations around the controller: an `ExternalSecret` materialises
the Secret the controller's Deployment reads its backend credentials
from, and a `PushSecret` next to an access whose credentials are
expensive to lose escrows them:

```yaml
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: shop-openid-escrow
  namespace: tenant1
spec:
  updatePolicy: IfNotExists
  deletionPolicy: None
  secretStoreRefs:
  - name: vault
    kind: ClusterSecretStore
  selector:
    secret:
      name: shop-openid
  data:
  - match:
      secretKey: clientSecret
      remoteRef:
        remoteKey: tenant1/shop-openid
```

`IfNotExists` writes the value once and never overwrites it, so
the vault keeps the first credential even if the Secret is later
re-minted with another; that is escrow, not synchronisation. The
apiVersion is the one of the External Secrets Operator release in
use.

A possible later feature: an access opts into escrow, and the
controller creates the `PushSecret` itself. It is not designed.

## Open questions

- **Lists of strings.** Redirect URIs and web origins are arrays; a
  site with several hosts per realm needs more than one value. A
  `stringList` type (comma-separated, each item checked against
  `pattern`, rendered as a JSON array) would cover it without
  admitting structure. Wanted now, or later?
- **Features beyond partial import.** Adding a client scope, an
  authentication flow or a realm attribute to existing realms needs
  admin calls per kind. Is creation-only enough for those?
- **Emptiness.** Should a realm with no users, no identity
  providers and no user federation count as empty, so that
  `AdoptEmpty` adopts it?
- **Access mode and `spec.role`.** The CRD's roles are `Reader`,
  `Writer` and `ReadWrite`, so this design selects the access mode
  by access parameter, not by a role value. For the later
  `service-account` mode: which realm-management roles does each
  role map to, and is `Writer` refused?
- **`defaultAccess`.** An access parameter default on the backend
  (`clientId: ${name}-openid`) would make the implicit access work.
  Worth a field next to `parameters:`?
- **Issuer.** The discovery document's issuer is right when
  Keycloak's hostname is configured; with a request-derived
  hostname it reflects the controller's URL. Is a backend override
  needed?
- **Family.** `keycloak` is alone, so it is not in a family (as
  `mysql` is not). A second identity provider driver would make a
  `realm` family, named for the resource-type key. Confirm the
  name.
- **Versions and tests.** Which Keycloak versions are supported,
  and e2e against Keycloak in dev mode for the scenarios the SPEC
  requires.
