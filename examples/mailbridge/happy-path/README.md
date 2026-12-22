# mailbridge / happy-path

**Scenario:** SPEC.md, End-to-end coverage #1, for the `mailbridge`
driver, with the revoke of the mail family's contract
([`docs/mail.md`](../../../docs/mail.md)). A site asks for outgoing
mail with a `Buckety` and a `BucketyAccess`, and sends with the
Secret without knowing that a mailbridge, and which upstream, is
behind it.

**Demonstrates:**

- A Buckety with no `spec.name` and no parameters: its sender is
  `site-mail@example.com`, the Buckety's name at the backend's
  domain.
- An access with `role: Writer`, and the Secret keys `mailbox`
  (resource-type key), `endpoint`, `apiKey` and `ca.crt` (the
  bridge's certificate is from a private CA).
- Grant writes the account `<namespace>/<access>` into the bridge's
  accounts Secret: the SHA-256 of the key, and the sender.
- A Job sends through the published mailbridge image with the key
  (202), is refused another from address (403), and the message
  arrives at the bridge's SMTP upstream (Mailpit, over STARTTLS).
- Deleting the access removes its account, and the bridge refuses
  the key (401) from its next reload on.

**Assertions** (`assert.sh`): Buckety and access `Ready`; the Secret
keys and values; `status.principal` is the account id; no
`ScopingNotImplemented` (the key is the access's own and sends only
as the sender); the account's hash and senders; the send Job
completes; after deleting the access, the account is gone and the
revoke Job sees 401.
