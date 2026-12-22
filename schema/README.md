# Standalone CR schemas

Whole-document JSON schemas for editor validation of Buckety and
BucketyAccess yamls, annotated the same way as
kubernetes-json-schema:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Yolean/buckety-controller/main/schema/buckety-blobstore.schema.json
```

"blobstore" is the user-facing name of the object-store driver
family (`pkg/drivers/objectstore`); the schema suffix uses the
name consumers reach for, the family package keeps the SPEC term.

The suffix picks a rung on a specialize/generalize ladder; a
maintainer moves a resource between rungs by switching the URL,
nothing else:

| Schema | spec.parameters accepts |
| --- | --- |
| `buckety.schema.json` | anything (string values) - any driver |
| `buckety-blobstore.schema.json` | object-store family-common only (`versioning`, `lifecycle` portable subset) - the resource stays provisionable on any bucket backend, gcs or s3 |
| `buckety-gcs.schema.json` | the full gcs driver set |
| `buckety-s3.schema.json` | the full s3 driver set |
| `buckety-kadm.schema.json` | the kadm driver set (`partitions`, `replicationFactor`, `config.*`) - kadm is not in a family |
| `buckety-mysql.schema.json` | the mysql driver set (`characterSet`, `collation`) - mysql is not in a family |
| `buckety-keycloak.schema.json` | the keycloak driver set (`realm`, `features`, and keys the backend declares for its snippets, checked at admission) - keycloak is not in a family |
| `buckety-mail.schema.json` | none: the mail family (`mailbridge`, `sendgrid`) takes no parameters, so a Buckety annotated with it provisions on either |
| `bucketyaccess.schema.json` | (BucketyAccess; parameters unconstrained) |
| `bucketyaccess-kadm.schema.json` | (BucketyAccess) the kadm access parameters (`consumerGroupPrefix`) |
| `bucketyaccess-keycloak.schema.json` | (BucketyAccess) the keycloak access parameters (`clientId`) |

Editor validation is documentation and early feedback, not
enforcement: the admission webhook remains the authority, and it
validates against the backend the CR actually names, not the
schema the file claims. The two agree by construction - both
compose from the same per-driver definitions.

Pin a release by ref, e.g.
`.../buckety-controller/v0.1.1/schema/...` (schemas ship from
v0.1.1; the v0.1.0 tag predates this directory), or track `main`.

Generated - do not edit by hand. Source of truth is the CRD
yamls (CR shape) plus
`pkg/drivers/<driver-or-family>/schema/<major.minor>/parameters.schema.json`
(parameters; the generator pins each driver's current schema
version). Regenerate with `go run ./scripts/gen-cr-schemas`;
CI fails if the output is not committed.
