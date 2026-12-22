# keycloak / backend-stickiness

**Scenario:** SPEC.md, End-to-end coverage #7, for the `keycloak`
driver: `status.backend` is stamped at first reconcile and sticky.
Renaming the backend in the controller config surfaces
`BackendUnavailable` on the existing realm's Buckety without
mutating its stamped backend; a new Buckety against the renamed
backend works; deletion with `retentionPolicy: Delete` blocks while
the backend is missing (the realm would be orphaned otherwise) and
completes, deleting the realm, once the backend is restored.

A keycloak realm has no implicit access, and its explicit accesses
hold no principal of their own (revoke is a no-op), so the block
shows on the Buckety itself (`deletion blocked`).
