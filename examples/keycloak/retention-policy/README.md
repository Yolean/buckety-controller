# keycloak / retention-policy

**Scenario:** SPEC.md, End-to-end coverage #6, for the `keycloak`
driver.

- `keep-me` (`Retain`, the default): deleting the `Buckety` keeps
  the realm, and the user its feature snippet made.
- `drop-me` (`Delete`): the realm is deleted, with its users,
  clients and sessions, in one call.

assert.sh deletes the retained realm at the end.
