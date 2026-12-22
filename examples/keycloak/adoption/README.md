# keycloak / adoption

**Scenario:** SPEC.md, End-to-end coverage #11 and *Adoption*, for
the `keycloak` driver: a `Buckety` whose resolved name collides with
an existing realm must not silently claim it, and deleting an
adopted `Buckety` must never delete a realm that predates it. This
is the migration path for realms made by earlier scripts.

A realm is empty when it has no users, identity providers or user
federation, and no clients beyond the ones Keycloak makes in every
realm (decision 3 in `docs/keycloak.md`). Before any of this, the
platform grants the controller the roles of each such realm's
`<realm>-realm` client in the master realm (`keycloak_grant_controller`
in `test/e2e/lib.sh`), as Keycloak grants the creator of a realm.

- `adopt-pre` collides with a pre-created realm holding a user: the
  default policy (AdoptEmpty) surfaces
  `Ready=False/BackendResourceExists`, stamps nothing and imports
  nothing. `spec.adoption: Adopt` unblocks it with
  `status.provenance=Adopted`: the user stays, the missing feature
  is imported (Event `FeatureImported`) and its client's secret
  reaches the access, and `SnippetDrift=True` shows where the realm
  differs from what the realm snippets would make (no
  `passwordPolicy`).
- `adopt-void` collides with a pre-created empty realm and adopts
  under the default policy.
- `adopt-ungranted` collides with an empty realm the controller has
  no roles on: it cannot look inside, so the realm counts as not
  empty and is refused with `BackendResourceExists`.
- `adopt-fresh` proves `provenance=Created`, and that a created
  realm still honours `retentionPolicy: Delete`.
- Deleting either adopted `Buckety` keeps its realm despite
  `retentionPolicy: Delete`; assert.sh deletes the pre-created realms
  at the end.
