# mailbridge / driver-version

**Scenario:** SPEC.md, Driver versioning and End-to-end coverage #9,
for the `mailbridge` driver, the same image rotation as
`examples/kadm/driver-version`.

A patch bump auto-applies and advances `status.driverBuildVersion`;
a major bump surfaces `DriverVersionIncompatible` and pauses
reconcile with `status.driverMajor` unchanged. The expected
versions derive from what the base image stamps, so the scenario
needs no knowledge of the driver's current version. It needs the
rotation images (`test/e2e/build-rotation-images.sh`, and
`E2E_IMAGE_BASE`, `E2E_IMAGE_PATCH`, `E2E_IMAGE_MAJOR`); without
them it logs SKIPPED.
