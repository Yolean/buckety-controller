# keycloak / naming-templates

**Scenario:** SPEC.md, End-to-end coverage #8, for the `keycloak`
driver: a `spec.name` with `${namespace}`, `${backend.zone}` and
`${label[...]}` resolves into `status.backendResourceName`, the realm
name, and is sticky against later label changes.

- The realm's snippets and the access's `clientId` render `${name}`
  as the resolved realm name: the Secret's `clientId` is
  `<realm>-openid` and the realm's `displayName` `Realm <realm>`.
- Admission refuses a template referencing a missing label, one that
  resolves to a name Keycloak's realm rules refuse (a `/`), and one
  outside the backend's `allowedNamePrefixes` (`${namespace}-`).

A label value cannot produce an illegal realm name: label values and
realm names share their characters (letters, digits, `-`, `_`, `.`),
so `bad-name.yaml` puts the illegal character in the template's
literal text.
