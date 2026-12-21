# sendgrid driver examples

A sender as `Buckety`, the cluster's SendGrid key and the region's
API host as `BucketyAccess`. The contract and the decisions are in
[`docs/mail.md`](../../docs/mail.md). Nothing here calls SendGrid:
the key slots hold random test values, and the scenarios check what
the driver writes.

| Path | What |
| --- | --- |
| `happy-path/` | `defaultAccess`, the region's endpoint, the active slot's key and its annotation, `Reader` refused |
| `key-rotation/` | switching the active slot rewrites every access Secret, and back |
| `backend-stickiness/`, `driver-version/`, `misconfigured-startup/` | e2e scenarios whose bodies every driver shares (`test/e2e/lib.sh`) |

The backend config the scenarios run with is
[`test/e2e/configs/sendgrid.yaml`](../../test/e2e/configs/sendgrid.yaml).
They run with the mailbridge ones; see *Running the e2e* in
[`examples/mailbridge/README.md`](../mailbridge/README.md)
(`IMPLEMENTATIONS=sendgrid` for these alone; `mail-secret.sh` makes
the key slots).
