# mailbridge / shared-sender

**Scenario:** two Bucketies on one address, and deleting one leaves
the other sending (`docs/mail.md`, *The sender*).

1. `site-a` resolves to `noreply` (`spec.name`), so its sender is
   `noreply@example.com`; its implicit access gets an account at the
   bridge. Provenance `Created`.
2. `site-b`, also `noreply`, is refused at first reconcile:
   `Ready=False`, `BackendResourceExists`, since an account lists the
   sender. With `adoption: Adopt` it joins the address (provenance
   `Adopted`) and its access gets an account and a key of its own.
3. Both send from the address (202), retrying until the bridge has
   loaded both accounts.
4. Deleting `site-a` (`retentionPolicy: Delete`, the Buckety whose
   deletion runs `DeleteBuckety`) removes only `site-a`'s account.
   Once the bridge refuses `site-a`'s key, `site-b` still sends from
   the address, and the message reaches the SMTP upstream.

A sender per site needs no adoption: see *One sender per site, or
one shared address* in `docs/mail.md`.
