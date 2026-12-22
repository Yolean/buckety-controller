# keycloak / multi-consumer

**Scenario:** SPEC.md, End-to-end coverage #2, for the `keycloak`
driver. The client mode hands out a client's secret, which belongs
to the client, not to the access: accesses naming one client share
its secret, accesses naming different clients get different ones,
and every access is `role: Reader` (decision 4 in
`docs/keycloak.md`). "Different roles" is therefore shown as the one
role the mode has, plus the refusal of the others.

**Demonstrates:**

- One realm with three clients: `<realm>-openid` (realm snippet
  `base.json`), `oauth2-proxy` (feature `20-oauth2-proxy.json`) and
  the public `spa` (feature `30-spa.json`).
- Two accesses naming `<realm>-openid` get the same secret; one
  naming `oauth2-proxy` gets that client's. All three carry
  `ScopingNotImplemented=True`.
- An access naming the public client, and one naming `broker`, a
  client Keycloak makes in every realm but no snippet defines, are
  `Ready=False` with reason `GrantFailed`, and get no Secret.
- A `Writer` access is refused at admission.
- A Job gets a token with each confidential client's Secret, and
  checks the token's `azp` names that client.
- Deletion blocks on explicit accesses (`BlockedByAccesses`);
  removing them deletes the realm (`retentionPolicy: Delete`).
