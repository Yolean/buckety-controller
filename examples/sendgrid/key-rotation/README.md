# sendgrid / key-rotation

**Scenario:** the sendgrid driver's rotation, first version
([`docs/mail.md`](../../../docs/mail.md), *Rotation*). Not one of the
SPEC's eleven; it is the sendgrid backend's own operation.

**Demonstrates:**

- Every access to a sendgrid backend gets the key of the active
  slot, and the slot (never the key) is on each Secret as the
  annotation `buckety.yolean.se/key-slot` and in each access's
  `status.principal` (`keys.a`).
- `role: Writer` with the cluster's key surfaces
  `ScopingNotImplemented=True`; `ReadWrite` does not.
- The operator switches `active` to the slot holding the new key and
  restarts the controller (here: the controller config Secret is
  replaced and the Deployment restarted, as a platform does). Every
  access Secret of the backend is rewritten with the new key within
  a periodic re-check, and each access gets a `PrincipalReplaced`
  Event, the cue to restart workloads that read the key once.
- Switching back works the same way.

**Assertions** (`assert.sh`): both Secrets carry slot a's key
(compared by hash) and annotation; after the switch, slot b's, with
`status.principal` `keys.b` and the Events; after switching back,
slot a's again. The original config is restored on any exit.
