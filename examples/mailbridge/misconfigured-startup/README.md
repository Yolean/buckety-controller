# mailbridge / misconfigured-startup

**Scenario:** SPEC.md, End-to-end coverage #10, for the `mailbridge`
driver: each broken config makes the controller exit non-zero with
a log message that is enough to diagnose the mistake. The assert
swaps the controller's config Secret, watches for the expected
message in the crash logs, and restores the original config
afterwards.

Variants:

- strict-decode failure: a typoed field (`endpiont`);
- missing required `domain`;
- `${VAR}` in `endpoint`: no field of the mail drivers' config takes
  environment substitution (they hold no credentials), and the
  message says so;
- an `http` endpoint: mailbridge takes mail over HTTPS only;
- a `localPart.pattern` that does not compile.

The accounts Secret and the CA are not read at startup: a missing or
broken accounts file is `Ready=False` on the Buckety, not a crash.
