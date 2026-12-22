// Package registry holds the Driver interface and a name -> Factory
// map populated by each driver package's init().
//
// The binary's compiled-in driver set is determined by which driver
// packages cmd/buckety/main.go imports for side effects.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// Driver is what a backend-specific package implements. The
// controller talks only to this interface; drivers do not know
// about CRDs.
type Driver interface {
	// Name is the driver name as it appears in
	// buckety-controller.yaml (backends[].driver).
	Name() string

	// Version is the running driver SemVer (typically injected
	// via -ldflags '-X .../<driver>.version=...'). The reconciler
	// stamps status.driverMajor at first reconcile and updates
	// status.driverBuildVersion on every compatible reconcile.
	Version() string

	// InspectBuckety probes the backend resource without mutating
	// or claiming it: does it exist, and does it hold content?
	// Called once per Buckety at first reconcile, before
	// EnsureBuckety, to decide adoption (SPEC §Adoption). Empty
	// means no live content: no current objects for buckets
	// (noncurrent versions and delete markers are not consulted),
	// no retained records for topics. A backend that cannot verify
	// emptiness (e.g. a provisioning credential without list
	// permission) reports Empty=false - unknown content is treated
	// as content.
	InspectBuckety(ctx context.Context, name string) (Inspection, error)

	// EnsureBuckety creates or updates the backend resource to
	// match req. Idempotent. Drift the driver can't reconcile in
	// place (e.g. Kafka partition shrink) surfaces as
	// ErrParameterDrift carrying a human-readable reason.
	EnsureBuckety(ctx context.Context, req EnsureRequest) error

	// DeleteBuckety removes the backend resource AND its contents
	// - PersistentVolume reclaimPolicy=Delete semantics; the
	// operator opted into data loss when choosing the policy.
	// Idempotent on NotFound. Called only when
	// Buckety.spec.retentionPolicy is Delete.
	//
	// Contents deletion is bounded per call: a driver empties a
	// slice of the resource and returns ErrDeletionInProgress
	// carrying human-readable progress when more remains; the
	// controller requeues promptly. Store-level protections the
	// data plane placed on individual items (object holds,
	// retention) are honoured, not fought: deletion blocks with an
	// error naming the protected items until they are released.
	DeleteBuckety(ctx context.Context, req DeleteRequest) error

	// GrantAccess returns the Secret payload to mint for a
	// BucketyAccess. v1alpha1 drivers may return the backend's
	// root credentials with Scoped=false; the reconciler then
	// surfaces ScopingNotImplemented=True on the BucketyAccess.
	GrantAccess(ctx context.Context, req GrantRequest) (GrantResult, error)

	// RevokeAccess tears down a per-access principal. No-op +
	// idempotent in v1alpha1 (no per-consumer scoping).
	RevokeAccess(ctx context.Context, principal string) error

	// ValidateParameters reports whether spec.parameters on a
	// Buckety is acceptable for this driver. Called by the
	// admission webhook on CREATE.
	ValidateParameters(params map[string]string) error

	// ValidateUpdateParameters reports whether the transition
	// from old to new is acceptable. Drivers reject changes to
	// keys they have declared immutable post-create (kadm
	// rejects replicationFactor changes, for instance: brokers
	// cannot re-assign partitions in place). Called by the
	// admission webhook on UPDATE.
	ValidateUpdateParameters(old, new map[string]string) error

	// ValidateAccessParameters validates BucketyAccess.spec.parameters.
	// Most drivers accept empty parameters in v1alpha1. Called by
	// the BucketyAccess reconciler before GrantAccess; admission
	// cannot resolve the driver when the Buckety does not exist yet.
	ValidateAccessParameters(params map[string]string) error

	// ValidateResourceName reports whether a resolved spec.name
	// template result is a legal backend resource name for this
	// driver (Kafka topic name rules, S3 bucket name rules, ...).
	// Per SPEC "Naming templates", a template that resolves to an
	// invalid backend name is rejected at admission; the reconciler
	// re-checks before stamping for webhook-disabled deployments.
	ValidateResourceName(name string) error
}

// Inspection is InspectBuckety's report.
type Inspection struct {
	// Exists is whether the backend resource is present.
	Exists bool
	// Empty is whether it holds no live content. Meaningful only
	// when Exists; false when emptiness cannot be verified.
	Empty bool
}

// EnsureRequest carries the resolved spec the controller has
// finished computing (template resolved, defaults applied).
type EnsureRequest struct {
	// Name is the resolved backend resource name (Kafka topic
	// name, S3 bucket name, ...). Pinned in
	// status.backendResourceName.
	Name string
	// Parameters is the effective parameter view (backend defaults
	// merged under spec.parameters, declared templated keys
	// resolved).
	Parameters map[string]string
	// Namespace and BucketyName identify the Buckety this request
	// reconciles. Drivers use them only to label what they report
	// (metrics); the backend resource is always Name.
	Namespace   string
	BucketyName string
	// OnChange, when non-nil, is called once per in-place
	// modification EnsureBuckety made to a backend resource that
	// already existed, after the backend acknowledged it. It is not
	// called when the resource is created, nor for a value that
	// already matched. The reconciler turns each call into an Event
	// and a log line, so changes the spec licenses (kadm partition
	// increases, topic config alters) stay visible even though they
	// need no human decision.
	OnChange func(Change)
	// OnSnippetDrift, when non-nil, receives the outcome of a
	// driver's comparison of the backend resource with what its
	// snippets would make today (the keycloak driver): one
	// human-readable entry per differing key, none when nothing
	// differs. A driver that did not compare on this pass does not
	// call it. Drift reported here is a report, not a failure: the
	// reconciler sets the SnippetDrift condition and leaves Ready
	// alone, unlike ErrParameterDrift.
	OnSnippetDrift func(drift []string)
}

// Change describes one in-place modification reported through
// EnsureRequest.OnChange.
type Change struct {
	// Reason is a CamelCase Event reason from a small fixed set per
	// driver (kadm: PartitionsAdded, TopicConfigChanged).
	Reason string
	// Parameter is the spec.parameters key whose value was applied
	// (partitions, config.retention.ms, ...).
	Parameter string
	// Old is the backend's value before the change, "" when the
	// backend reported none. New is the value now applied.
	Old, New string
}

// DeleteRequest carries what DeleteBuckety needs to tear down the
// backend resource and any per-resource principals the driver
// provisioned for it.
type DeleteRequest struct {
	// Name is the resolved backend resource name, from
	// status.backendResourceName.
	Name string
	// Parameters is the same effective view EnsureBuckety received;
	// drivers that provisioned per-resource principals from
	// parameters (gcs serviceAccount) find them here at teardown.
	Parameters map[string]string
}

// GrantRequest carries the resolved access intent.
type GrantRequest struct {
	// BucketyName is the resolved backend resource name the
	// access is being minted for. Empty when BySelector.
	BucketyName string
	// BySelector says the access has a bucketySelector: one
	// principal over BucketyNames, the resolved names of every
	// Buckety it is granted (sorted, possibly none), instead of
	// BucketyName. Only drivers with the optional capability
	// SupportsSelector get such requests. The Secret then carries
	// no resource-type key, so that it does not change when a
	// Buckety is granted or withdrawn.
	BySelector   bool
	BucketyNames []string
	// AccessNamespace and AccessName identify the BucketyAccess.
	// Drivers that create one backend principal per access (mysql
	// users) derive its name from them; the others ignore them.
	AccessNamespace string
	AccessName      string
	// BucketyNamespace is the namespace of the referenced Buckety,
	// which differs from AccessNamespace for a shared Buckety. Empty
	// when BySelector.
	BucketyNamespace string
	// Role is BucketyAccess.spec.role. v1alpha1 drivers
	// typically ignore this and return Scoped=false.
	Role string
	// Parameters is BucketyAccess.spec.parameters.
	Parameters map[string]string
	// BucketyParameters is the referenced Buckety's effective
	// parameter view, identical to what EnsureBuckety received.
	// Drivers that mint per-resource principals read their knobs
	// from here (gcs serviceAccount); drivers without such
	// parameters ignore it.
	BucketyParameters map[string]string
	// ExistingSecretData is the current content of the access's
	// credentials Secret, nil when it does not exist yet. This is
	// what makes minting idempotent for credentials that are only
	// retrievable at creation (GCS SA keys, HMAC secrets):
	// GrantAccess runs on every reconcile and its result rewrites
	// the Secret, so such a driver MUST return the existing data
	// unchanged and mint only when it is absent or positively
	// invalid. A changed Principal makes the reconciler revoke the
	// previous one, which is irreversible - so "not found" from an
	// eventually consistent backend listing is not grounds to
	// mint: it is what a just-minted credential looks like.
	ExistingSecretData map[string][]byte
}

// GrantResult is what the driver hands back for a BucketyAccess.
type GrantResult struct {
	// SecretData is the flat key/value pairs the controller
	// writes to the minted Secret. Keys per SPEC §Secret output;
	// every driver MUST include the resource-type key (topic,
	// bucket, database, ...) carrying the backend identity.
	SecretData map[string][]byte
	// Principal is a stable identifier for the access-side
	// identity. v1alpha1 drivers may return the backend's root
	// principal name. Stamped into BucketyAccess.status.principal.
	Principal string
	// Scoped reports whether the credentials in SecretData are
	// actually scoped to Role. v1alpha1: false. The reconciler
	// surfaces ScopingNotImplemented=True when this is false and
	// Role != ReadWrite.
	Scoped bool
	// Revocable reports whether Principal names a credential
	// minted for THIS access that RevokeAccess must remove
	// backend-side (a gcs SA key), as opposed to a shared static
	// principal whose revoke is a no-op. Stamped into
	// status.principalRevocable; the reconciler blocks deletion
	// on a missing backend only for revocable principals, so
	// static-credential accesses keep v1alpha1's release
	// semantics.
	Revocable bool
	// Minted reports that this call created Principal on the
	// backend, as opposed to returning the one already carried by
	// ExistingSecretData. The reconciler revokes a minted
	// principal whose Secret write then fails: nothing holds it,
	// nothing records it, and left alone it would count against
	// backend key quotas forever.
	Minted bool
	// SecretAnnotations are annotations the controller sets on the
	// minted Secret, for facts about the credential that are not
	// credentials and not consumer keys (the sendgrid driver's key
	// slot). Keys must be under AnnotationPrefix. The controller
	// owns that prefix on the Secrets it mints: an annotation under
	// it that the driver no longer returns is removed.
	SecretAnnotations map[string]string
}

// AnnotationPrefix is the prefix of GrantResult.SecretAnnotations
// keys.
const AnnotationPrefix = "buckety.yolean.se/"

// Factory builds a Driver from its raw `config:` block as it
// appears in buckety-controller.yaml. The block is delivered as
// json.RawMessage so each driver decodes strictly with its own
// types.
type Factory func(rawConfig json.RawMessage) (Driver, error)

// TemplatedParameters returns the Buckety parameter keys the
// driver declares as template-resolved, or nil for drivers
// without the optional capability. Declared keys' values are run
// through the restricted parameter-template grammar
// (template.ResolveParameters) by the controller and webhook
// before validation and before every driver call; backend
// parameter defaults for declared keys skip driver validation at
// startup, since they only resolve per resource.
func TemplatedParameters(d Driver) []string {
	if t, ok := d.(interface{ TemplatedParameters() []string }); ok {
		return t.TemplatedParameters()
	}
	return nil
}

// ForgetBuckety tells a driver with the optional capability that
// the Buckety namespace/name is gone, so it can drop what it keeps
// per Buckety, such as the metric series it exports. Drivers
// without it are skipped. The controller calls it on every backend
// once the object no longer exists, whatever its retentionPolicy:
// DeleteBuckety runs only for retentionPolicy=Delete.
func ForgetBuckety(d Driver, namespace, name string) {
	if f, ok := d.(interface{ ForgetBuckety(namespace, name string) }); ok {
		f.ForgetBuckety(namespace, name)
	}
}

// SupportsSelector reports whether d grants one principal many
// resources (registry.GrantRequest.BySelector), which an access with
// bucketySelector needs. Drivers opt in with the optional capability
// SupportsSelector() bool.
func SupportsSelector(d Driver) bool {
	s, ok := d.(interface{ SupportsSelector() bool })
	return ok && s.SupportsSelector()
}

// RestoresFromSecret reports whether d, handed ExistingSecretData,
// recreates a principal that RevokeAccess removed, so the credential
// the Secret carries works again (a user with the Secret's password).
// A revoked principal of a driver without it is gone for good (a gcs
// service account key): the reconciler then deletes the Secret along
// with the revocation, so that access resuming mints a new one.
// Drivers opt in with the optional capability RestoresFromSecret()
// bool.
func RestoresFromSecret(d Driver) bool {
	s, ok := d.(interface{ RestoresFromSecret() bool })
	return ok && s.RestoresFromSecret()
}

// AccessRequest identifies a BucketyAccess for validation: the
// namespace and name it lives under, its role (the CRD defaults it
// to ReadWrite) and its parameters.
type AccessRequest struct {
	Namespace  string
	Name       string
	Role       string
	Parameters map[string]string
}

// ValidateAccess validates a BucketyAccess against driver d. Drivers
// whose rules depend on the access's namespace or role (kadm: the
// consumerGroupPrefix must start with the namespace, and Reader and
// ReadWrite need one when credentials are scoped) implement
// ValidateAccess(AccessRequest); the others are asked
// ValidateAccessParameters. The admission webhook and the
// BucketyAccess reconciler both call this, so they agree.
func ValidateAccess(d Driver, req AccessRequest) error {
	if v, ok := d.(interface{ ValidateAccess(AccessRequest) error }); ok {
		return v.ValidateAccess(req)
	}
	return d.ValidateAccessParameters(req.Parameters)
}

// SecretReader returns the data of the Secret namespace/name. The
// controller reads it from the API server uncached: such Secrets
// (a broker CA in the Kafka namespace) are not the controller's own
// and carry no owned label. An empty namespace is the controller's
// own namespace.
type SecretReader func(ctx context.Context, namespace, name string) (map[string][]byte, error)

// SecretUpdater reads the Secret namespace/name from the API server,
// calls mutate with its data (never nil), and writes the data back
// when mutate reports a change. A write that conflicts with another
// writer reads and mutates again, so mutate must be repeatable. A
// Secret that does not exist is mutated from empty data and created
// when mutate reports a change. An empty namespace is the
// controller's own namespace.
type SecretUpdater func(ctx context.Context, namespace, name string, mutate func(data map[string][]byte) (changed bool, err error)) error

// UseSecretUpdater hands u to drivers with the optional capability
// UseSecretUpdater(SecretUpdater): drivers whose backend reads its
// credentials from a Secret the controller writes, such as the
// mailbridge driver's accounts Secret. Drivers without it are
// skipped. Called once at startup, before the manager starts.
func UseSecretUpdater(d Driver, u SecretUpdater) {
	if s, ok := d.(interface{ UseSecretUpdater(SecretUpdater) }); ok {
		s.UseSecretUpdater(u)
	}
}

// UseSecretReader hands r to drivers with the optional capability
// UseSecretReader(SecretReader): drivers that take material from a
// Secret the controller cannot mount, such as the kadm driver's
// broker CA. Drivers without it are skipped. Called once at startup,
// before the manager starts.
func UseSecretReader(d Driver, r SecretReader) {
	if u, ok := d.(interface{ UseSecretReader(SecretReader) }); ok {
		u.UseSecretReader(r)
	}
}

// ConfigMapReader returns the data of the ConfigMap name in the
// controller's own namespace. The controller reads it from the API
// server uncached, which RBAC on that one object by resourceNames
// allows.
type ConfigMapReader func(ctx context.Context, name string) (map[string]string, error)

// UseConfigMapReader hands r to drivers with the optional capability
// UseConfigMapReader(ConfigMapReader): drivers that read platform
// material from a ConfigMap, such as the keycloak driver's snippets.
// Drivers without it are skipped. Called once at startup, before the
// manager starts.
func UseConfigMapReader(d Driver, r ConfigMapReader) {
	if u, ok := d.(interface{ UseConfigMapReader(ConfigMapReader) }); ok {
		u.UseConfigMapReader(r)
	}
}

// UseBackendDefaults hands the backend entry's defaults map to
// drivers with the optional capability
// UseBackendDefaults(map[string]string), which resolve ${backend.X}
// themselves (the keycloak driver's snippet templates). Drivers
// without it are skipped. config.Load calls it once per backend.
func UseBackendDefaults(d Driver, defaults map[string]string) {
	if u, ok := d.(interface{ UseBackendDefaults(map[string]string) }); ok {
		u.UseBackendDefaults(defaults)
	}
}

// CheckRequiredParameters reports a key that drivers with the
// optional capability RequiredParameters() []string require and the
// effective parameters lack. It is checked on the merged view only
// (admission and reconcile), never on backend defaults alone, so a
// required key may come from either.
func CheckRequiredParameters(d Driver, params map[string]string) error {
	r, ok := d.(interface{ RequiredParameters() []string })
	if !ok {
		return nil
	}
	for _, k := range r.RequiredParameters() {
		if _, ok := params[k]; !ok {
			return fmt.Errorf("parameters.%s is required (in spec.parameters or as a backend parameter default)", k)
		}
	}
	return nil
}

// UpdateWarnings returns admission warnings for an accepted change
// of a Buckety's effective parameters from old to new, from drivers
// with the optional capability
// UpdateWarnings(old, new map[string]string) []string: changes the
// driver accepts but will not apply to an existing resource.
func UpdateWarnings(d Driver, oldParams, newParams map[string]string) []string {
	if w, ok := d.(interface {
		UpdateWarnings(old, new map[string]string) []string
	}); ok {
		return w.UpdateWarnings(oldParams, newParams)
	}
	return nil
}

// NamePrefixesRequired returns why a backend on d must set
// allowedNamePrefixes, or "" when it need not: drivers with the
// optional capability NamePrefixesRequired() string, such as kadm
// with per-access credentials, whose isolation between namespaces
// holds only when each namespace is confined to its own names.
// An explicit empty list satisfies it.
func NamePrefixesRequired(d Driver) string {
	if r, ok := d.(interface{ NamePrefixesRequired() string }); ok {
		return r.NamePrefixesRequired()
	}
	return ""
}

// ErrParameterDrift is the typed error EnsureBuckety returns when
// it observes drift on the backend it cannot reconcile in place
// (e.g. Kafka partition shrink). The controller maps this to a
// ParameterDrift=True condition.
type ErrParameterDrift struct {
	Reason string
}

func (e *ErrParameterDrift) Error() string {
	return "parameter drift: " + e.Reason
}

// IsParameterDrift reports whether err is or wraps an
// ErrParameterDrift.
func IsParameterDrift(err error) bool {
	var d *ErrParameterDrift
	return errors.As(err, &d)
}

// ErrSnippet is the typed error a driver returns when snippets it
// reads cannot be used: a missing ConfigMap or key, a document that
// is not what the driver needs, or a placeholder that does not
// render. The controller surfaces it as Ready=False with reason
// SnippetError, distinct from a failure of the backend.
type ErrSnippet struct {
	Err error
}

func (e *ErrSnippet) Error() string { return "snippet error: " + e.Err.Error() }

func (e *ErrSnippet) Unwrap() error { return e.Err }

// IsSnippetError reports whether err is or wraps an ErrSnippet.
func IsSnippetError(err error) bool {
	var s *ErrSnippet
	return errors.As(err, &s)
}

// ErrProvisioningInProgress is the typed error EnsureBuckety
// returns when the backend needs a moment rather than a fix: a
// freshly created GCS service account is not yet usable as an
// IAM member (propagation takes seconds, occasionally longer),
// so the first bucket binding is EXPECTED to be refused. Not a
// failure: the controller surfaces Progress with a Normal event
// and requeues promptly, instead of a Warning + backoff that
// misreports a merely-young resource as broken.
type ErrProvisioningInProgress struct {
	Progress string
}

func (e *ErrProvisioningInProgress) Error() string {
	return "provisioning in progress: " + e.Progress
}

// IsProvisioningInProgress reports whether err is or wraps an
// ErrProvisioningInProgress.
func IsProvisioningInProgress(err error) bool {
	var p *ErrProvisioningInProgress
	return errors.As(err, &p)
}

// ErrDeletionInProgress is the typed error DeleteBuckety returns
// when a bounded slice of recursive deletion completed but
// contents remain. Not a failure: the controller surfaces
// Progress on the resource and requeues promptly while slices
// make progress.
type ErrDeletionInProgress struct {
	Progress string
	// Stalled says this pass removed nothing and the resource is
	// still not deletable (a writer racing the teardown, contents
	// the listing does not show). The controller then backs off
	// instead of re-listing every 2 s; the zero value means the
	// pass made progress.
	Stalled bool
}

func (e *ErrDeletionInProgress) Error() string {
	return "deletion in progress: " + e.Progress
}

// IsDeletionInProgress reports whether err is or wraps an
// ErrDeletionInProgress.
func IsDeletionInProgress(err error) bool {
	var d *ErrDeletionInProgress
	return errors.As(err, &d)
}

// IsDeletionStalled reports whether err is or wraps an
// ErrDeletionInProgress whose pass made no progress.
func IsDeletionStalled(err error) bool {
	var d *ErrDeletionInProgress
	return errors.As(err, &d) && d.Stalled
}

// ---- registry ----

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
	versions  = map[string]string{}
)

// Register adds a driver factory under name, with the driver's
// running SemVer (the package version var, already ldflags-injected
// by init() time). Intended for init(). Panics on duplicate name --
// the binary's driver list is compile-time, so a duplicate is a
// programmer error.
func Register(name, version string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[name]; dup {
		panic(fmt.Sprintf("driver %q already registered", name))
	}
	factories[name] = f
	versions[name] = version
}

// Lookup returns the factory for name, or false if unknown.
func Lookup(name string) (Factory, bool) {
	mu.RLock()
	defer mu.RUnlock()
	f, ok := factories[name]
	return f, ok
}

// Names returns the set of registered driver names. Order is
// arbitrary; callers that want determinism should sort.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	return out
}

// Versions returns registered driver names mapped to their running
// SemVer, for startup logging and --version output.
func Versions() map[string]string {
	mu.RLock()
	defer mu.RUnlock()
	out := make(map[string]string, len(versions))
	for k, v := range versions {
		out[k] = v
	}
	return out
}
