# keycloak / misconfigured-startup

**Scenario:** SPEC.md, End-to-end coverage #10, for the `keycloak`
driver: each broken config makes the controller exit non-zero with
a log message that is enough to diagnose the mistake. The assert
swaps the controller's config Secret, watches for the expected
message in the crash logs, and restores the original config
afterwards.

Variants:

- strict-decode failure: a typoed field (`ulr`);
- missing required `snippets.configMap`;
- undefined `${VAR}` without a default in `clientSecret`;
- a declared snippet parameter named `realm`, one of the driver's
  own parameters;
- a backend parameter default (`passwordMinLength: "4"`) that its
  declaration refuses (`minimum: 8`): defaults are checked against
  their declarations at startup, not first at a tenant's apply.

The snippets ConfigMap is not read at startup (it may change, or
arrive later, without a restart), so a missing ConfigMap or key is
not a startup error: it is `Ready=False` with reason `SnippetError`
on the Buckety, which `parameter-mutation` shows.
