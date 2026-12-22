# sendgrid / misconfigured-startup

**Scenario:** SPEC.md, End-to-end coverage #10, for the `sendgrid`
driver: each broken config makes the controller exit non-zero with
a log message that is enough to diagnose the mistake. The assert
swaps the controller's config Secret, watches for the expected
message in the crash logs, and restores the original config
afterwards.

Variants:

- strict-decode failure: a typoed field (`regoin`);
- missing required `region` (no default: drivers have none);
- `${VAR}` in a slot's `secretRef`: the key comes from the Secret
  the slot names, read through the API, never from the environment;
- a third slot `c`: the slots are `a` and `b`;
- `active` naming a slot that is not configured.

The key slots' Secrets are not read at startup: a missing one is
`Ready=False` on the Buckety, not a crash.
