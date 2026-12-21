// Package bucketyaccess reconciles BucketyAccess to a flat
// `secretKeyRef`-friendly Secret. Implicit access creation lives
// in the Buckety reconciler; this one only sees real
// BucketyAccess resources (implicit or explicit).
package bucketyaccess

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"k8s.io/client-go/tools/record"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/controller/cadence"
	"github.com/Yolean/buckety-controller/pkg/controller/status"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/sharing"
)

// Reconciler reconciles BucketyAccess resources.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config *config.Loaded
	// Recheck is the periodic re-check cadence returned from every
	// settled reconcile; zero disables it (tests).
	Recheck time.Duration
	// startup spreads the first grant check over settled accesses
	// after a controller start across one re-check period.
	startup cadence.Startup
	// Recorder emits Events alongside failure conditions so
	// `kubectl describe` tells the story; nil disables (tests).
	Recorder record.EventRecorder
	// Live reads straight from the apiserver, bypassing the
	// manager cache. The cache only carries Secrets labelled
	// LabelOwnedSecret, so Secret existence checks MUST use this
	// reader: an unlabelled Secret (pre-existing foreign one, or
	// one minted before the label existed) is invisible to the
	// cache, and a cached lookup would wrongly report it absent.
	// Wired from mgr.GetAPIReader(); nil falls back to the cached
	// client (only acceptable in tests without cache scoping).
	Live client.Reader
}

// liveReader returns the uncached reader, or the cached client
// when tests have not wired one.
func (r *Reconciler) liveReader() client.Reader {
	if r.Live != nil {
		return r.Live
	}
	return r.Client
}

// surface sets a condition and, when that is a transition from
// base, emits an Event under the same reason.
func (r *Reconciler) surface(access, base *bucketyv1.BucketyAccess, typ string, st metav1.ConditionStatus, reason, msg, eventType string) {
	status.Event(r.Recorder, access, base.Status.Conditions, typ, st, reason, eventType, reason, msg)
	status.Set(&access.Status.Conditions, typ, st, reason, msg, access.Generation)
}

// SetupWithManager registers this controller with the manager.
// Buckety updates re-enqueue every BucketyAccess that references
// the changed Buckety, or whose bucketySelector matches or matched
// it; without this, an access created at the same instant as its
// Buckety races against the Buckety reaching Ready and sits at
// WaitingForBuckety until the periodic requeue fires, and a changed
// sharedWith or label would take effect only then. Namespace label
// changes re-enqueue the accesses in that namespace that reach into
// other namespaces, since sharedWith selects namespaces by label.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bucketyv1.BucketyAccess{}).
		Owns(&corev1.Secret{}).
		Watches(&bucketyv1.Buckety{}, handler.EnqueueRequestsFromMapFunc(r.bucketyToAccesses)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.namespaceToAccesses),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(r)
}

// bucketyToAccesses returns Reconcile requests for every
// BucketyAccess, in any namespace, whose bucketyRef names bky, whose
// bucketySelector matches bky's labels, or whose status lists bky as
// granted or excluded (a label removed since).
func (r *Reconciler) bucketyToAccesses(ctx context.Context, obj client.Object) []reconcile.Request {
	bky, ok := obj.(*bucketyv1.Buckety)
	if !ok {
		return nil
	}
	accesses := &bucketyv1.BucketyAccessList{}
	if err := r.List(ctx, accesses); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range accesses.Items {
		a := &accesses.Items[i]
		match := sharing.Refers(a, bky)
		if !match && sharing.Selects(a) {
			match = sharing.Granted(a, bky.Namespace, bky.Name) || sharing.Excluded(a, bky.Namespace, bky.Name)
			if sel, err := sharing.Selector(a); !match && err == nil {
				match = sel.Matches(labels.Set(bky.Labels))
			}
		}
		if match {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: a.Namespace, Name: a.Name,
			}})
		}
	}
	return out
}

// namespaceToAccesses maps a Namespace event to the accesses in it
// that sharedWith decides on: those with a bucketySelector or a
// bucketyRef into another namespace.
func (r *Reconciler) namespaceToAccesses(ctx context.Context, obj client.Object) []reconcile.Request {
	accesses := &bucketyv1.BucketyAccessList{}
	if err := r.List(ctx, accesses, client.InNamespace(obj.GetName())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range accesses.Items {
		a := &accesses.Items[i]
		if sharing.Selects(a) || sharing.RefNamespace(a) != a.Namespace {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: a.Namespace, Name: a.Name,
			}})
		}
	}
	return out
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("bucketyaccess", req.NamespacedName)

	var access bucketyv1.BucketyAccess
	if err := r.Get(ctx, req.NamespacedName, &access); err != nil {
		if apierrors.IsNotFound(err) {
			r.startup.Forget(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if sharing.Selects(&access) {
		return r.reconcileSelector(ctx, req, &access)
	}

	// Resolve the Buckety to find the backend + driver early.
	var bky bucketyv1.Buckety
	bkyErr := r.Get(ctx, types.NamespacedName{Namespace: sharing.RefNamespace(&access), Name: access.Spec.BucketyRef.Name}, &bky)

	// Deletion path. SPEC: deletion blocks on RevokeAccess
	// succeeding - and since gcs 0.2 a principal can be a live
	// key, so the skip paths here must never silently orphan one.
	if !access.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&access, bucketyv1.FinalizerCleanup) {
			switch {
			case bkyErr != nil && !apierrors.IsNotFound(bkyErr):
				// Transient Buckety read failure: retry instead of
				// falling through to a finalizer removal that would
				// skip revocation.
				return ctrl.Result{}, bkyErr
			case bkyErr == nil:
				backend, ok := r.Config.Lookup(bky.Spec.Backend)
				// A backend name that now runs another driver cannot
				// revoke what the Buckety's driver granted: its
				// RevokeAccess would succeed without touching the
				// credential (a mailbridge account would keep
				// sending). Treated as missing.
				if ok && bky.Status.Driver != "" && backend.Driver.Name() != bky.Status.Driver {
					if access.Status.PrincipalRevocable {
						return r.blockDeletion(ctx, &access,
							fmt.Sprintf("backend %q now runs driver %q, not %q, which granted it; restore the backend's driver to let this BucketyAccess go", bky.Spec.Backend, backend.Driver.Name(), bky.Status.Driver))
					}
					ok = false
				}
				if !ok && access.Status.PrincipalRevocable {
					return r.blockDeletion(ctx, &access,
						fmt.Sprintf("backend %q is not registered in buckety-controller.yaml; restore it to let this BucketyAccess go", bky.Spec.Backend))
				}
				if ok {
					if err := backend.Driver.RevokeAccess(ctx, access.Status.Principal); err != nil {
						log.Error(err, "RevokeAccess failed")
						return ctrl.Result{}, err
					}
				}
			default:
				// Buckety already gone (NotFound): no backend can be
				// resolved and no operator remedy would ever unblock,
				// so the finalizer is released. The systematic route
				// here - the implicit access, owner-ref-GC'd after
				// its Buckety - is prevented by the Buckety
				// reconciler deleting it BEFORE releasing its own
				// finalizer, so revocation ran with the Buckety
				// still present.
			}
			controllerutil.RemoveFinalizer(&access, bucketyv1.FinalizerCleanup)
			if err := r.Update(ctx, &access); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Ensure finalizer. Patch (no optimistic lock) tolerates a
	// concurrent modification of the resource between our Get and
	// our write - common when a Buckety just created this implicit
	// access and several reconcile events fire in quick succession.
	// Return immediately; the patch's own watch event brings the
	// next reconcile with the finalizer in place.
	if !controllerutil.ContainsFinalizer(&access, bucketyv1.FinalizerCleanup) {
		patch := client.MergeFrom(access.DeepCopy())
		controllerutil.AddFinalizer(&access, bucketyv1.FinalizerCleanup)
		return ctrl.Result{}, r.Patch(ctx, &access, patch)
	}

	// Snapshot for status patching; tolerates concurrent RV bumps
	// that .Update can't.
	baseAccess := access.DeepCopy()

	if bkyErr != nil {
		if apierrors.IsNotFound(bkyErr) {
			r.surface(&access, baseAccess, "Ready", metav1.ConditionFalse, "BucketyNotFound",
				fmt.Sprintf("Buckety %q not found in namespace %q", access.Spec.BucketyRef.Name, sharing.RefNamespace(&access)), corev1.EventTypeWarning)
			return ctrl.Result{}, r.patchStatus(ctx, &access, baseAccess)
		}
		return ctrl.Result{}, bkyErr
	}

	// A Buckety whose name its namespace may no longer use (the
	// annotation that allowed it was withdrawn) keeps its backend
	// resource, but no access to it: the principal is revoked and
	// forgotten (see revokeWithReason for the Secret). Checked
	// before the Ready wait, since such a Buckety is not Ready. The
	// name belongs to the Buckety's namespace, which for a shared
	// Buckety is not the access's.
	if bky.Status.BackendResourceName != "" {
		if backend, ok := r.Config.Lookup(bky.Status.Backend); ok && backend.RestrictsNames() {
			notAllowed, err := r.nameNotAllowed(ctx, backend, &bky)
			if err != nil {
				return ctrl.Result{}, err
			}
			if notAllowed != nil {
				return r.revokeWithReason(ctx, &access, baseAccess, backend, "NameNotAllowed",
					fmt.Sprintf("access revoked: the Buckety's name %v", notAllowed))
			}
		}
	}

	// A Buckety in another namespace must admit this access through
	// its sharedWith, on every pass: an entry or a namespace label
	// can be withdrawn. Not admitted, the principal is revoked, as
	// for a name no longer allowed.
	if bky.Namespace != access.Namespace {
		admitted, err := r.admitted(ctx, &access, &bky)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !admitted {
			backend, ok := r.Config.Lookup(bky.Status.Backend)
			if !ok {
				backend, ok = r.Config.Lookup(bky.Spec.Backend)
			}
			msg := fmt.Sprintf("Buckety %s/%s does not share with namespace %q as %s (spec.sharedWith)", bky.Namespace, bky.Name, access.Namespace, sharing.Role(&access))
			if !ok {
				r.surface(&access, baseAccess, "Ready", metav1.ConditionFalse, "NotShared", msg, corev1.EventTypeWarning)
				return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, r.patchStatus(ctx, &access, baseAccess)
			}
			return r.revokeWithReason(ctx, &access, baseAccess, backend, "NotShared", "access revoked: "+msg)
		}
	}

	// Buckety must be Ready and have its backend resource name
	// stamped before we can mint a Secret.
	if bky.Status.BackendResourceName == "" || !isReady(&bky) {
		status.Set(&access.Status.Conditions, "Ready", metav1.ConditionFalse,
			"WaitingForBuckety",
			"Buckety is not Ready yet; will retry",
			access.Generation)
		_ = r.patchStatus(ctx, &access, baseAccess)
		return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, nil
	}

	backend, ok := r.Config.Lookup(bky.Status.Backend)
	if !ok {
		r.surface(&access, baseAccess, "Ready", metav1.ConditionFalse, "BackendUnavailable",
			fmt.Sprintf("backend %q is not registered in buckety-controller.yaml", bky.Status.Backend), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, &access, baseAccess)
	}

	// The Buckety's resolved parameter view rides along on the
	// grant so drivers can find per-resource principals (gcs
	// serviceAccount) without knowing about CRDs.
	bkyParams, err := backend.ResolvedParameters(bky.Name, bky.Namespace, bky.Spec.Parameters)
	if err != nil {
		r.surface(&access, baseAccess, "Ready", metav1.ConditionFalse, "ParameterTemplate", err.Error(), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, &access, baseAccess)
	}

	return r.grant(ctx, req, &access, baseAccess, backend, registry.GrantRequest{
		BucketyName:       bky.Status.BackendResourceName,
		BucketyNamespace:  bky.Namespace,
		BucketyParameters: bkyParams,
	}, nil)
}

// blockDeletion keeps the finalizer of an access whose minted
// credential has no backend to be revoked against (missing, or
// running another driver); why says which. Letting the
// finalizer go would orphan it, so deletion blocks with the same
// remedy as Buckety deletion under retentionPolicy=Delete: restore
// the backend in buckety-controller.yaml. Static shared principals
// (Revocable=false) release as in v1alpha1 - their revoke is a
// no-op, and blocking them would wedge scenarios like backend
// renames.
func (r *Reconciler) blockDeletion(ctx context.Context, access *bucketyv1.BucketyAccess, why string) (ctrl.Result, error) {
	base := access.DeepCopy()
	msg := fmt.Sprintf("cannot revoke principal %q: %s", access.Status.Principal, why)
	status.Event(r.Recorder, access, base.Status.Conditions, "Ready", metav1.ConditionFalse, "BackendUnavailable",
		corev1.EventTypeWarning, "DeletionBlocked", msg)
	status.Set(&access.Status.Conditions, "Ready", metav1.ConditionFalse, "BackendUnavailable", msg, access.Generation)
	if err := r.patchStatus(ctx, access, base); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, nil
}

// nameNotAllowed checks bky's frozen name against the prefixes its
// namespace may use on backend. The first error is the reason it is
// not allowed, the second a failure to read the Namespace.
// Revocation is confirmed by a live read: the cache may not have
// the annotation that allows the name yet.
func (r *Reconciler) nameNotAllowed(ctx context.Context, backend config.Backend, bky *bucketyv1.Buckety) (notAllowed, readErr error) {
	for i, rd := range []client.Reader{r.Client, r.Live} {
		if rd == nil {
			break
		}
		var ns corev1.Namespace
		err := rd.Get(ctx, client.ObjectKey{Name: bky.Namespace}, &ns)
		if apierrors.IsNotFound(err) && i == 0 && r.Live != nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		if notAllowed = backend.CheckName(bky.Status.BackendResourceName, bky.Namespace, ns.Annotations); notAllowed == nil {
			return nil, nil
		}
	}
	return notAllowed, nil
}

// admitted reports whether bky's sharedWith admits access, by the
// labels of the access's Namespace and its role. A denial is
// confirmed by live reads of the Namespace and the Buckety: the
// cache may lag a label or an entry applied together with the
// access, and revocation ends a running client's grant.
func (r *Reconciler) admitted(ctx context.Context, access *bucketyv1.BucketyAccess, bky *bucketyv1.Buckety) (bool, error) {
	readers := []client.Reader{r.Client}
	if r.Live != nil {
		readers = append(readers, r.Live)
	}
	for i, rd := range readers {
		var ns corev1.Namespace
		err := rd.Get(ctx, client.ObjectKey{Name: access.Namespace}, &ns)
		if apierrors.IsNotFound(err) && i+1 < len(readers) {
			continue
		}
		if err != nil {
			return false, err
		}
		target := bky
		if i > 0 {
			var live bucketyv1.Buckety
			if err := rd.Get(ctx, client.ObjectKeyFromObject(bky), &live); err != nil {
				return false, err
			}
			target = &live
		}
		if sharing.Admits(target, access.Namespace, ns.Labels, sharing.Role(access)) {
			return true, nil
		}
	}
	return false, nil
}

// grant is the part of a pass both kinds of access share once the
// backend and the resources are known: validation, the Secret gate,
// GrantAccess, the Secret write and status. grants, for an access
// with bucketySelector, is written to status.grants after a
// successful grant; nil for a single Buckety.
func (r *Reconciler) grant(ctx context.Context, req ctrl.Request, access, baseAccess *bucketyv1.BucketyAccess, backend config.Backend, greq registry.GrantRequest, grants []bucketyv1.Grant) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("bucketyaccess", req.NamespacedName)

	// Access validation, also done at admission when the webhook
	// runs and the Buckety exists; admission cannot resolve the
	// driver when the Buckety does not exist yet, so this is the
	// authoritative check for BucketyAccess parameters.
	if err := registry.ValidateAccess(backend.Driver, registry.AccessRequest{
		Namespace:  access.Namespace,
		Name:       access.Name,
		Role:       string(access.Spec.Role),
		Parameters: access.Spec.Parameters,
	}); err != nil {
		r.surface(access, baseAccess, "Ready", metav1.ConditionFalse, "InvalidParameters", err.Error(), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, access, baseAccess)
	}

	// Refuse to touch a Secret this BucketyAccess does not control:
	// adopting an orphan Secret in place would clobber its data and
	// later garbage-collect it with the access. This also covers a
	// Secret still owned by a deleted predecessor access (GC lag):
	// the conflict clears on a later requeue once the old Secret is
	// gone. Live read, not cache: foreign Secrets carry no
	// LabelOwnedSecret and are invisible to the scoped informer.
	//
	// The gate runs BEFORE GrantAccess: drivers may mint live
	// credentials there (a GCS SA key), and minting for a Secret we
	// then refuse to write would leak an unrecorded credential. The
	// read also feeds ExistingSecretData, which is what lets such
	// drivers return the already-minted credential unchanged
	// instead of minting on every reconcile.
	var existing corev1.Secret
	getErr := r.liveReader().Get(ctx, types.NamespacedName{Namespace: access.Namespace, Name: access.Spec.CredentialsSecretName}, &existing)
	switch {
	case getErr == nil && !metav1.IsControlledBy(&existing, access):
		msg := fmt.Sprintf("secret %q exists and is not managed by this BucketyAccess; delete it or pick another credentialsSecretName", access.Spec.CredentialsSecretName)
		r.surface(access, baseAccess, "Ready", metav1.ConditionFalse, "SecretConflict", msg, corev1.EventTypeWarning)
		if err := r.patchStatus(ctx, access, baseAccess); err != nil {
			return ctrl.Result{}, err
		}
		// Periodic requeue notices when the conflicting Secret goes
		// away (an unowned Secret's deletion maps to no watch).
		return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, nil
	case getErr != nil && !apierrors.IsNotFound(getErr):
		return ctrl.Result{}, getErr
	}
	var existingData map[string][]byte
	if getErr == nil {
		existingData = existing.Data
	}

	// After a controller start, an access that was Ready for its
	// current generation and still has its Secret waits for its
	// first grant check like for a periodic re-check, instead of
	// every access calling the backend (a login, a key listing) in
	// the start-up burst. A missing Secret, a new generation or a
	// failing access is handled at once. An access with
	// bucketySelector is not settled while what it should be
	// granted differs from what it was.
	settled := getErr == nil &&
		access.Status.ObservedGeneration == access.Generation &&
		meta.IsStatusConditionTrue(access.Status.Conditions, "Ready") &&
		equality.Semantic.DeepEqual(access.Status.Grants, grants)
	if d := r.startup.Defer(req.NamespacedName, settled, r.Recheck); d > 0 {
		return ctrl.Result{RequeueAfter: d}, nil
	}

	greq.AccessNamespace = access.Namespace
	greq.AccessName = access.Name
	greq.Role = string(access.Spec.Role)
	greq.Parameters = access.Spec.Parameters
	greq.ExistingSecretData = existingData
	res, err := backend.Driver.GrantAccess(ctx, greq)
	if err != nil {
		r.surface(access, baseAccess, "Ready", metav1.ConditionFalse, "GrantFailed", err.Error(), corev1.EventTypeWarning)
		_ = r.patchStatus(ctx, access, baseAccess)
		return ctrl.Result{}, err
	}

	// Mint/update the Secret with this BucketyAccess as owner.
	// Built on the live read above instead of
	// controllerutil.CreateOrUpdate, whose cached read would miss
	// an owned-but-unlabelled Secret (minted by an older version)
	// and dead-end in AlreadyExists on the Create attempt. The
	// update path stamps LabelOwnedSecret, which is what migrates
	// pre-label Secrets into the scoped cache.
	err = r.writeSecret(ctx, access, &existing, apierrors.IsNotFound(getErr), res.SecretData, res.SecretAnnotations)
	if err != nil {
		// A credential minted in this pass and not written anywhere
		// is held by nobody and recorded nowhere: status.principal
		// still names its predecessor, so neither a retry (which
		// reuses the Secret's key) nor deletion (which revokes the
		// recorded principal) would ever reach it. Revoke it now;
		// the retry mints again. Best effort - a failure here is
		// logged, and the write error is what the status carries.
		if res.Minted && res.Revocable {
			if rerr := backend.Driver.RevokeAccess(ctx, res.Principal); rerr != nil {
				log.Error(rerr, "revoking the credential minted for a failed secret write", "principal", res.Principal)
			}
		}
		if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			// The namespace is going away and will take this
			// BucketyAccess with it; retrying with backoff only
			// churns the workqueue and floods the log.
			log.Info("secret write skipped; namespace is terminating")
			return ctrl.Result{}, nil
		}
		r.surface(access, baseAccess, "Ready", metav1.ConditionFalse, "SecretWriteFailed", err.Error(), corev1.EventTypeWarning)
		_ = r.patchStatus(ctx, access, baseAccess)
		return ctrl.Result{}, err
	}

	// A changed principal means GrantAccess re-minted (the Secret
	// was lost, hand-edited, or its key invalidated): revoke the
	// replaced credential now that the Secret carries its
	// successor. Without this, every re-mint orphans a live key
	// on the gcs SA until GCP's 10-keys-per-SA cap wedges
	// Keys.Create permanently.
	// Ordering makes it self-healing: status.principal keeps
	// naming the old key until revocation succeeds, so a failure
	// retries here while GrantAccess keeps returning the
	// already-written replacement.
	if old := access.Status.Principal; old != "" && old != res.Principal {
		if rerr := backend.Driver.RevokeAccess(ctx, old); rerr != nil {
			r.surface(access, baseAccess, "Ready", metav1.ConditionFalse, "RevokeFailed", rerr.Error(), corev1.EventTypeWarning)
			_ = r.patchStatus(ctx, access, baseAccess)
			return ctrl.Result{}, rerr
		}
		// A replaced credential is invisible from the resource
		// otherwise: Ready stays True and the Secret looks fine,
		// while a consumer that loaded the old key once is now
		// broken. The event is what tells an operator to restart
		// such consumers, or that an unrequested rotation happened.
		if r.Recorder != nil {
			r.Recorder.Event(access, corev1.EventTypeNormal, "PrincipalReplaced",
				fmt.Sprintf("credential re-minted: %q revoked, secret %q now carries %q; restart consumers that loaded the secret once", old, access.Spec.CredentialsSecretName, res.Principal))
		}
	}
	access.Status.Principal = res.Principal
	access.Status.PrincipalRevocable = res.Revocable
	if greq.BySelector {
		access.Status.Grants = grants
	}

	// ScopingNotImplemented if the driver is not actually
	// scoping per role and the user asked for something other
	// than ReadWrite.
	if !res.Scoped && access.Spec.Role != "" && access.Spec.Role != bucketyv1.RoleReadWrite {
		status.Set(&access.Status.Conditions, "ScopingNotImplemented", metav1.ConditionTrue,
			"DriverIgnoresRole",
			fmt.Sprintf("driver %q v1alpha1 does not scope credentials per role; got root creds despite role=%q", backend.Driver.Name(), access.Spec.Role),
			access.Generation)
	} else {
		meta.RemoveStatusCondition(&access.Status.Conditions, "ScopingNotImplemented")
	}

	minted := fmt.Sprintf("secret %q minted for backend resource %q", access.Spec.CredentialsSecretName, greq.BucketyName)
	if greq.BySelector {
		minted = fmt.Sprintf("secret %q minted for %d backend resources (status.grants)", access.Spec.CredentialsSecretName, len(greq.BucketyNames))
	}
	status.Event(r.Recorder, access, baseAccess.Status.Conditions, "Ready", metav1.ConditionTrue, "SecretMinted",
		corev1.EventTypeNormal, "SecretMinted", minted)
	status.Set(&access.Status.Conditions, "Ready", metav1.ConditionTrue, "SecretMinted", "", access.Generation)
	access.Status.ObservedGeneration = access.Generation
	if err := r.patchStatus(ctx, access, baseAccess); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, nil
}

// revokeWithReason revokes the access's principal, because its
// Buckety's name is outside the namespace's allowed prefixes
// (NameNotAllowed) or the Buckety no longer shares with it
// (NotShared). The Secret is kept when the driver restores the
// revoked principal from it (registry.RestoresFromSecret), so that
// the same credential works again when the grant resumes. Otherwise
// a revoked credential minted for the access is dead, and handed back
// as ExistingSecretData it could pass for a live one: the Secret is
// deleted, before status forgets the principal, and resuming mints a
// new credential.
func (r *Reconciler) revokeWithReason(ctx context.Context, access, base *bucketyv1.BucketyAccess, backend config.Backend, reason, msg string) (ctrl.Result, error) {
	if p := access.Status.Principal; p != "" {
		if err := backend.Driver.RevokeAccess(ctx, p); err != nil {
			r.surface(access, base, "Ready", metav1.ConditionFalse, "RevokeFailed", err.Error(), corev1.EventTypeWarning)
			_ = r.patchStatus(ctx, access, base)
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Info("principal revoked", "principal", p, "reason", reason, "message", msg)
		if access.Status.PrincipalRevocable && !registry.RestoresFromSecret(backend.Driver) {
			deleted, err := r.deleteOwnedSecret(ctx, access)
			if err != nil {
				return ctrl.Result{}, err
			}
			if deleted {
				msg += fmt.Sprintf("; secret %q deleted with the revoked credential, a new one is minted if access resumes", access.Spec.CredentialsSecretName)
			}
		}
		access.Status.Principal = ""
		access.Status.PrincipalRevocable = false
	}
	r.surface(access, base, "Ready", metav1.ConditionFalse, reason, msg, corev1.EventTypeWarning)
	if err := r.patchStatus(ctx, access, base); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: cadence.Recheck(r.Recheck)}, nil
}

// deleteOwnedSecret deletes the access's credentials Secret if the
// access controls it, and reports whether one was deleted.
func (r *Reconciler) deleteOwnedSecret(ctx context.Context, access *bucketyv1.BucketyAccess) (bool, error) {
	var secret corev1.Secret
	err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: access.Namespace, Name: access.Spec.CredentialsSecretName}, &secret)
	if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(&secret, access)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := r.Delete(ctx, &secret, client.Preconditions{UID: &secret.UID}); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

// writeSecret creates or updates the access's credentials Secret
// with owner-ref, LabelOwnedSecret, the driver's data and the
// driver's annotations: those under registry.AnnotationPrefix are
// exactly annotations, others on the Secret are kept. existing is
// the live-read state (ignored when notFound); a no-op update is
// skipped so steady-state requeues do not bump resourceVersion.
func (r *Reconciler) writeSecret(ctx context.Context, access *bucketyv1.BucketyAccess, existing *corev1.Secret, notFound bool, data map[string][]byte, annotations map[string]string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      access.Spec.CredentialsSecretName,
			Namespace: access.Namespace,
		},
	}
	if !notFound {
		secret = existing.DeepCopy()
	}
	if err := controllerutil.SetControllerReference(access, secret, r.Scheme); err != nil {
		return err
	}
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	secret.Labels[bucketyv1.LabelOwnedSecret] = "true"
	for k := range secret.Annotations {
		if _, keep := annotations[k]; strings.HasPrefix(k, registry.AnnotationPrefix) && !keep {
			delete(secret.Annotations, k)
		}
	}
	for k, v := range annotations {
		if !strings.HasPrefix(k, registry.AnnotationPrefix) {
			return fmt.Errorf("driver annotation %q is not under %s", k, registry.AnnotationPrefix)
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[k] = v
	}
	if len(secret.Annotations) == 0 {
		secret.Annotations = nil
	}
	secret.Type = corev1.SecretTypeOpaque
	secret.Data = data
	if notFound {
		return r.Create(ctx, secret)
	}
	if equality.Semantic.DeepEqual(existing, secret) {
		return nil
	}
	return r.Update(ctx, secret)
}

// patchStatus writes status only when something OTHER than
// condition messages changed since base
// (status.ChangedBeyondMessages has the rationale; the loop it
// prevents is ISSUE_status_message_reconcile_loop.md), and keeps
// base's lastTransitionTime on conditions whose status did not
// change against base (status.KeepTransitionTimes), so a
// reconcile that finds nothing changed writes nothing. The write
// outlives the pass's context, so a pass cut short by the reconcile
// timeout still records why.
func (r *Reconciler) patchStatus(ctx context.Context, access, base *bucketyv1.BucketyAccess) error {
	status.KeepTransitionTimes(base.Status.Conditions, access.Status.Conditions)
	if !status.ChangedBeyondMessages(&base.Status, &access.Status, func(s *bucketyv1.BucketyAccessStatus) *[]metav1.Condition { return &s.Conditions }) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), status.WriteTimeout)
	defer cancel()
	return r.Status().Patch(ctx, access, client.MergeFrom(base))
}

func isReady(bky *bucketyv1.Buckety) bool {
	return meta.IsStatusConditionTrue(bky.Status.Conditions, "Ready")
}
