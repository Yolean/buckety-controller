# mailbridge / backend-stickiness

**Scenario:** SPEC.md, End-to-end coverage #7, for the `mailbridge`
driver: `status.backend` is stamped at first reconcile and sticky.
Renaming the backend in the controller config surfaces
`BackendUnavailable` on the existing Buckety without mutating its
stamped backend; a new Buckety against the renamed backend works.

The Buckety's implicit access holds an account at the bridge, a
revocable principal, so while the backend is missing the access's
deletion blocks (`cannot revoke principal`) and with it the
Buckety's; once the backend is restored, both go and the account is
removed from the accounts Secret.
