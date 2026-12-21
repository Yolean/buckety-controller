# sendgrid / backend-stickiness

**Scenario:** SPEC.md, End-to-end coverage #7, for the `sendgrid`
driver: `status.backend` is stamped at first reconcile and sticky.
Renaming the backend in the controller config surfaces
`BackendUnavailable` on the existing Buckety without mutating its
stamped backend; a new Buckety against the renamed backend works;
deletion with `retentionPolicy: Delete` blocks while the backend is
missing and completes once it is restored.

The implicit access holds the cluster's key, not a principal of its
own, so the block shows on the Buckety itself (`deletion blocked`).
