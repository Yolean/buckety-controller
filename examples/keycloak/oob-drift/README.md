# keycloak / oob-drift

**Scenario:** SPEC.md, End-to-end coverage #4, for the `keycloak`
driver. Each change is made in Keycloak as its admin; the controller
repairs what the design says it owns on a periodic re-check, and
reports the rest (decision 2 in `docs/keycloak.md`).

1. A client secret regenerated in Keycloak reaches the access
   Secret: the controller reads the client's secret on every pass.
2. A value written into the Secret's `clientSecret` is replaced by
   the client's secret: the controller copies the secret, it never
   sets one.
3. A deleted access Secret is minted again, with the same secret.
4. A feature's client deleted by a realm admin is imported again,
   with a new secret (Event `FeatureImported`), which reaches its
   access's Secret.
5. A realm setting the realm snippets set (`displayName`) changed by
   a realm admin is reported as `SnippetDrift=True`, with `Ready`
   unaffected, and is not reverted; restoring it clears the
   condition.
6. A realm deleted out of band is created again from its snippets,
   features included, and both access Secrets carry the new clients'
   secrets. Its users, being data, are gone with it.

Not repaired, by design: a client that only a realm snippet defines
(`<realm>-openid`), when deleted from an existing realm, is not
created again, since realm snippets apply at creation only; its
accesses turn `Ready=False` with reason `GrantFailed`.
