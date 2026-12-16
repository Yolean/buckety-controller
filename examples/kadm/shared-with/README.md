# kadm / shared-with

**Scenario:** SPEC.md section "Sharing across namespaces": a
Buckety's `sharedWith` admits accesses in other namespaces, in both
directions.

- **Many readers of one topic.** The platform's `Buckety/events`
  shares with namespaces labelled `e2e.buckety.yolean.se/tenant:
  "true"` as `Reader`. A tenant's `BucketyAccess` names it with
  `bucketyRef.namespace` and gets a Secret in its own namespace.
- **One writer of many topics.** The platform's
  `BucketyAccess/user-states` has a `bucketySelector` instead of a
  `bucketyRef`: one principal and one Secret, granted every Buckety
  labelled `e2e.buckety.yolean.se/grant: user-states` whose
  `sharedWith` admits the platform namespace as `Writer`. Each
  tenant opts in on its own Buckety.

The e2e backend is Redpanda without SASL, so the Secrets carry the
shared connection details (no per-access users or ACLs). The
scenario asserts admission, the grant bookkeeping (`status.grants`,
`status.excluded`, conditions) and revocation; the ACLs themselves
are covered by the kadm integration test against Apache Kafka
(`test/integration/kafka.sh`).

The scenario namespace is the platform. `assert.sh` creates two
tenant namespaces, `<scenario>-ta` (labelled as a tenant) and
`<scenario>-tb` (not), and deletes them when it passes.

**Assertions** (`assert.sh`):

1. A Reader in the labelled tenant is admitted, turns Ready, and its
   Secret in the tenant namespace names the platform's topic.
2. The same access in the unlabelled tenant is refused at
   admission.
3. The selector access is Ready with no match, and its Secret has
   `bootstrap` and no `topic` key.
4. The tenant whose Buckety shares with the platform is granted;
   the one whose Buckety does not is in `status.excluded` as
   `NotShared`, with the `Excluded` condition `True`. Once it opts
   in, both are granted.
5. The tenant namespace loses its label: its Reader turns
   `Ready=False` with reason `NotShared` and keeps its Secret; the
   label back, it is Ready again.
6. A tenant withdraws its `sharedWith`: the selector access drops it
   from `status.grants`.
7. Deleting the platform's Buckety is blocked by the tenant's
   access, named `<namespace>/<name>` in `BlockedByAccesses`, until
   that access is deleted.
