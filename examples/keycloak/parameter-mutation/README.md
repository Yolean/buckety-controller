# keycloak / parameter-mutation

**Scenario:** SPEC.md, End-to-end coverage #3, for the `keycloak`
driver.

Realm snippets apply when the realm is created and features only
add what is missing (decision 2 in `docs/keycloak.md`). So the
keycloak driver has no immutable parameter to refuse: every valid
change is accepted, and the ones an existing realm does not follow
come with an admission warning that says so. The SPEC's "immutable
change rejected at admission" does not apply; the scenario asserts
the warnings, and the refusal of invalid values, instead.

**A change reconciled to Keycloak:**

- adding a feature imports it into the existing realm (its user
  appears) and records the Event `FeatureImported`.

**Changes accepted with a warning, not applied:**

- a declared parameter (`passwordMinLength` 12 to 16): the realm's
  `passwordPolicy` is unchanged, `SnippetDrift=True` names it (with
  its Event), and `Ready` stays `True`; changing it back clears
  `SnippetDrift`;
- removing a feature: its user stays.

**A snippet the ConfigMap lacks:** admission does not read the
ConfigMap (a Buckety applied with it must not depend on their
order), so `99-missing.json` is accepted and the Buckety turns
`Ready=False` with reason `SnippetError`, naming the ConfigMap and
key; listing the features as before makes it `Ready` again.

**Refused at admission:** `passwordMinLength` below its declared
minimum, or not an integer; a `redirectUris` item outside its
declared pattern; an undeclared parameter; a feature listed twice;
an access without `clientId`, or with an unknown access parameter.
An access admitted before its Buckety (`role: ReadWrite`) is refused
by the reconciler: `Ready=False`, reason `InvalidParameters`, no
Secret.
