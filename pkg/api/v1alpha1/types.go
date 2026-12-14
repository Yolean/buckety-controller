// Package v1alpha1 holds the Buckety + BucketyAccess Go types.
// Source of truth for the CRD shape; the YAML in deploy/kustomize/crd/
// must stay in sync.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// GroupName is the API group hosting Buckety + BucketyAccess.
	GroupName = "buckety.yolean.se"
	// Version is the served+stored CRD version.
	Version = "v1alpha1"

	// FinalizerCleanup runs DeleteBuckety / RevokeAccess on the
	// driver side before the resource is removed.
	FinalizerCleanup = "buckety.yolean.se/cleanup"

	// LabelImplicit marks an implicit BucketyAccess materialised
	// from Buckety.spec.defaultAccess. The controller reclaims
	// the resource (and its Secret, via owner-ref) when an
	// explicit BucketyAccess targets the same Buckety or when
	// defaultAccess is removed.
	LabelImplicit = "buckety.yolean.se/implicit"

	// LabelOwnedSecret ("true") marks every Secret the controller
	// mints. The manager cache is scoped to this label for
	// v1.Secret, so the informer footprint tracks buckety usage
	// instead of the cluster's total Secret count (a multi-site
	// cluster OOMKilled the controller at default limits before
	// this scoping). Consequence: any Secret without the label is
	// invisible to the cached client, so reads that must see
	// foreign Secrets (the SecretConflict safety check) go through
	// the live API reader. Secrets minted by older versions gain
	// the label on their next reconcile (periodic requeue at the
	// latest), which also re-admits them to the cache.
	LabelOwnedSecret = "buckety.yolean.se/owned"

	// AnnotationAllowedNamePrefixes, on a Namespace, lists more
	// prefixes (comma-separated) that the namespace's Bucketies may
	// resolve their names to, on backends that set
	// allowedNamePrefixes in buckety-controller.yaml. It belongs on
	// the Namespace because a namespaced role cannot edit that.
	AnnotationAllowedNamePrefixes = "buckety.yolean.se/allowed-name-prefixes"
)

// RetentionPolicy controls what happens to the backend resource
// when the Buckety is deleted.
// +kubebuilder:validation:Enum=Retain;Delete
type RetentionPolicy string

const (
	RetentionRetain RetentionPolicy = "Retain"
	RetentionDelete RetentionPolicy = "Delete"
)

// AdoptionPolicy controls whether a Buckety may claim a backend
// resource that already exists at first reconcile. See SPEC.md
// section "Adoption".
// +kubebuilder:validation:Enum=AdoptEmpty;Adopt
type AdoptionPolicy string

const (
	// AdoptionAdoptEmpty (the default) adopts a pre-existing
	// resource only when it holds no live content; a non-empty
	// resource surfaces Ready=False/BackendResourceExists instead
	// of being silently claimed.
	AdoptionAdoptEmpty AdoptionPolicy = "AdoptEmpty"
	// AdoptionAdopt claims a pre-existing resource even when it
	// holds content.
	AdoptionAdopt AdoptionPolicy = "Adopt"
)

// Provenance records whether the controller created the backend
// resource or claimed a pre-existing one. Sticky from first
// reconcile. DeleteBuckety only ever runs for ProvenanceCreated;
// adopted resources are always retained (SPEC.md "Adoption").
type Provenance string

const (
	ProvenanceCreated Provenance = "Created"
	ProvenanceAdopted Provenance = "Adopted"
)

// Role is advisory in v1alpha1: drivers do not yet scope
// credentials per role. Drivers surface a ScopingNotImplemented
// condition rather than silently treating Reader as ReadWrite.
// +kubebuilder:validation:Enum=Reader;Writer;ReadWrite
type Role string

const (
	RoleReader    Role = "Reader"
	RoleWriter    Role = "Writer"
	RoleReadWrite Role = "ReadWrite"
)

// DefaultAccess is the single-consumer shortcut. The controller
// materialises an implicit BucketyAccess with this shape; the
// implicit resource is reclaimed when an explicit BucketyAccess
// arrives or when this field is removed. See SPEC.md §Implicit
// access.
type DefaultAccess struct {
	// +kubebuilder:default=ReadWrite
	Role                  Role   `json:"role,omitempty"`
	CredentialsSecretName string `json:"credentialsSecretName"`
}

// BucketySpec is the user-authored portion of a Buckety.
type BucketySpec struct {
	// Backend is a registered backend name from
	// buckety-controller.yaml. Immutable.
	Backend string `json:"backend"`

	// Name is an optional template resolved at first reconcile
	// and frozen in status.backendResourceName. Defaults to
	// metadata.name. Immutable.
	Name string `json:"name,omitempty"`

	// Parameters is opaque at the CRD level (preserve-unknown);
	// the controller's webhook validates against the resolved
	// driver's parameters schema.
	Parameters map[string]string `json:"parameters,omitempty"`

	// RetentionPolicy decides whether DeleteBuckety runs on the
	// backend when this Buckety is deleted. Defaults to Retain.
	// +kubebuilder:default=Retain
	RetentionPolicy RetentionPolicy `json:"retentionPolicy,omitempty"`

	// Adoption controls what happens when the resolved backend
	// resource already exists at first reconcile. AdoptEmpty (the
	// default) adopts only content-free resources; Adopt claims a
	// resource with pre-existing content. Adopted resources are
	// never deleted from the backend, whatever retentionPolicy
	// says. Mutable so a gate-blocked Buckety can be unblocked in
	// place. See SPEC.md section "Adoption".
	// +kubebuilder:default=AdoptEmpty
	Adoption AdoptionPolicy `json:"adoption,omitempty"`

	// DefaultAccess materialises an implicit BucketyAccess. See
	// SPEC.md §Implicit access for the lifecycle and the
	// migration corner cases.
	DefaultAccess *DefaultAccess `json:"defaultAccess,omitempty"`

	// SharedWith admits BucketyAccess objects in other namespaces,
	// by the access's namespace and role. Accesses in this
	// Buckety's own namespace need no entry. Removing an entry
	// revokes the accesses it admitted. See SPEC.md section
	// "Sharing across namespaces".
	SharedWith []SharedWith `json:"sharedWith,omitempty"`
}

// SharedWith is one sharing rule of a Buckety: accesses in the
// namespaces the selector matches may hold the listed roles.
type SharedWith struct {
	// NamespaceSelector selects namespaces by their labels. It must
	// not be empty; kubernetes.io/metadata.name, which the API
	// server sets, names a namespace in a way its own users cannot
	// change.
	NamespaceSelector metav1.LabelSelector `json:"namespaceSelector"`
	// Roles the selected namespaces' accesses may hold.
	Roles []Role `json:"roles"`
}

// BucketyStatus carries reconcile state. Several fields are
// sticky from first reconcile (see SPEC.md §Buckety shape).
type BucketyStatus struct {
	// ObservedGeneration advances when metadata.generation has
	// been fully reconciled (backend resource AND any access
	// Secrets are in sync). Until then it lags and Ready=False.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Backend is the name of the backend this resource reconciled
	// against at first reconcile. Sticky.
	Backend string `json:"backend,omitempty"`

	// Driver is the driver behind status.backend at first
	// reconcile. Sticky.
	Driver string `json:"driver,omitempty"`

	// DriverMajor is the major SemVer of the driver at first
	// reconcile. Gates compatibility. Sticky. No omitempty: 0 is a
	// legitimate stamped value for 0.x drivers and must serialize,
	// otherwise the field never reaches the API server (a merge
	// patch of 0 -> 0 has no diff).
	DriverMajor int `json:"driverMajor"`

	// DriverBuildVersion is the full SemVer of the binary that
	// most recently reconciled this resource. Informational.
	DriverBuildVersion string `json:"driverBuildVersion,omitempty"`

	// BackendResourceName is the resolved name template. Sticky.
	BackendResourceName string `json:"backendResourceName,omitempty"`

	// Provenance is Created when the controller made the backend
	// resource and Adopted when it claimed a pre-existing one
	// (empty resources adopt by default, non-empty ones need
	// spec.adoption=Adopt). Sticky. Empty on resources stamped by
	// controllers predating adoption tracking; those keep the old
	// deletion behavior.
	Provenance Provenance `json:"provenance,omitempty"`

	// Conditions follow the standard meta/v1 shape. Required
	// conditions per SPEC.md §Open implementation choices:
	// Ready, Reconciling, BackendUnavailable,
	// DriverVersionIncompatible, ParameterDrift,
	// BlockedByAccesses, ScopingNotImplemented.
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bky
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name=Backend,type=string,JSONPath=`.status.backend`
// +kubebuilder:printcolumn:name=Driver,type=string,JSONPath=`.status.driver`
// +kubebuilder:printcolumn:name=Resource,type=string,JSONPath=`.status.backendResourceName`
// +kubebuilder:printcolumn:name=Ready,type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type Buckety struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BucketySpec   `json:"spec,omitempty"`
	Status BucketyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type BucketyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Buckety `json:"items"`
}

// BucketyRef references a Buckety by name, in the access's own
// namespace unless Namespace is set. A Buckety in another namespace
// must admit the access through its spec.sharedWith.
type BucketyRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// BucketyAccessSpec is the user-authored portion of a BucketyAccess.
type BucketyAccessSpec struct {
	// BucketyRef names the one Buckety this access is for.
	// Immutable. Exactly one of BucketyRef and BucketySelector is
	// set.
	BucketyRef BucketyRef `json:"bucketyRef,omitzero"`

	// BucketySelector makes this access one principal over every
	// Buckety, in any namespace, whose labels it matches and whose
	// sharedWith admits this access's namespace and role (Bucketies
	// in the access's own namespace need no sharedWith). Only
	// drivers that grant one principal many resources support it
	// (kadm). The Secret then carries no resource-type key;
	// status.grants lists what is granted.
	BucketySelector *metav1.LabelSelector `json:"bucketySelector,omitempty"`

	// Backend is required with BucketySelector, and only Bucketies
	// on this backend are matched: one credential belongs to one
	// backend. Immutable.
	Backend string `json:"backend,omitempty"`

	// CredentialsSecretName is the Secret minted in this
	// namespace. Immutable.
	CredentialsSecretName string `json:"credentialsSecretName"`

	// Role is advisory in v1alpha1 (see Role docs). Mutable so
	// upgrades to a scope-aware driver can take effect without
	// recreating the resource.
	// +kubebuilder:default=ReadWrite
	Role Role `json:"role,omitempty"`

	// Parameters is opaque at the CRD level; validated by the
	// driver's parameters schema.
	Parameters map[string]string `json:"parameters,omitempty"`
}

// BucketyAccessStatus carries reconcile state.
type BucketyAccessStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Principal is the backend-side identity granted access.
	// v1alpha1: typically the backend's root principal because
	// per-consumer scoping is not implemented.
	Principal string `json:"principal,omitempty"`

	// PrincipalRevocable is whether Principal names a credential
	// the driver minted for this access and must revoke
	// backend-side (a gcs SA key), as opposed to a shared static
	// principal whose revoke is a no-op. Deletion with the backend
	// missing from config blocks only for revocable principals;
	// static ones release as in v1alpha1.
	PrincipalRevocable bool `json:"principalRevocable,omitempty"`

	// Grants lists, for an access with bucketySelector, the
	// Bucketies its principal was last granted, sorted by namespace
	// and name.
	Grants []Grant `json:"grants,omitempty"`

	// Excluded lists, for an access with bucketySelector, the
	// Bucketies its selector matches that it is not granted, and
	// why, sorted by namespace and name.
	Excluded []Exclusion `json:"excluded,omitempty"`

	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// Exclusion is one Buckety an access's bucketySelector matches
// without a grant. Reason is one of NotShared (no sharedWith entry
// admits the access's namespace and role), OtherBackend,
// NotProvisioned (no backend resource name yet), NotReady (never
// Ready since it matched), NameNotAllowed (its name is outside its
// namespace's allowed prefixes) and Deleting.
type Exclusion struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
}

// Grant is one Buckety granted to an access with bucketySelector.
type Grant struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Resource is the Buckety's status.backendResourceName.
	Resource string `json:"resource"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bka
// +kubebuilder:subresource:status
type BucketyAccess struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BucketyAccessSpec   `json:"spec,omitempty"`
	Status BucketyAccessStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type BucketyAccessList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BucketyAccess `json:"items"`
}
