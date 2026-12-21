# sendgrid / happy-path

**Scenario:** SPEC.md, End-to-end coverage #1, for the `sendgrid`
driver ([`docs/mail.md`](../../../docs/mail.md)). Nothing calls
SendGrid: the scenario checks what a workload would get.

**Demonstrates:**

- A Buckety with `defaultAccess` and no parameters: its sender is
  `site-mail@example.com`, the Buckety's name at the backend's
  domain.
- The Secret keys `mailbox` (resource-type key), `endpoint` (the
  backend's region, `eu`: `https://api.eu.sendgrid.com`) and `apiKey`
  (the active slot's key), and no `ca.crt` (SendGrid's certificate
  is public).
- The slot on the Secret (annotation `buckety.yolean.se/key-slot`)
  and in `status.principal` (`keys.a`).
- `role: Reader` is refused at admission: mail is send-only.

**Assertions** (`assert.sh`): Buckety and implicit access `Ready`;
the Secret's keys and values, the key compared with slot a's by hash;
the annotation and principal; no `ScopingNotImplemented` for
ReadWrite; the Reader access refused with a message that says why.
