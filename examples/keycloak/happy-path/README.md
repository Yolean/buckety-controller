# keycloak / happy-path

**Scenario:** SPEC.md, End-to-end coverage #1, for the `keycloak`
driver. A keycloak realm has no `defaultAccess` (its access names a
client, and `defaultAccess` carries no parameters), so the single
consumer is one explicit `BucketyAccess`.

**Demonstrates:**

- `spec.name: ${namespace}-${name}`, within the backend's
  `allowedNamePrefixes`.
- The realm made from the backend's default realm snippet
  (`base.json`), with `passwordMinLength` from a backend default and
  `redirectUris` (a `stringList`) from the Buckety, completed with
  two feature snippets by partial import.
- An access with `role: Reader` and `clientId: ${name}-openid`, and
  the Secret keys `realm` (resource-type key), `issuer`, `clientId`,
  `clientSecret`.
- A Job gets a token with the Secret by client credentials grant.

**Assertions** (`assert.sh`): Buckety and access `Ready`; the Secret
keys and values; `status.principal` `<realm>/<clientId>`;
`ScopingNotImplemented=True` (the secret is the client's, shared by
every access naming it); the features' client and user exist; the
Job completes.
