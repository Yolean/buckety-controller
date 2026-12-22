package bucketyaccess

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/controller/status"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/sharing"
)

// Exclusion reasons in status.excluded (bucketyv1.Exclusion).
const (
	excludedNotShared      = "NotShared"
	excludedOtherBackend   = "OtherBackend"
	excludedNotProvisioned = "NotProvisioned"
	excludedNotReady       = "NotReady"
	excludedNameNotAllowed = "NameNotAllowed"
	excludedDeleting       = "Deleting"
)

// maxExcludedInMessage bounds the Excluded condition's message;
// status.excluded has the full list.
const maxExcludedInMessage = 10

// reconcileSelector reconciles an access with bucketySelector: one
// principal on spec.backend whose grants follow the Bucketies the
// selector matches and that admit the access. Every pass aligns the
// grants to the current match, so a Buckety that stops sharing,
// loses its label or is deleted is withdrawn by the same call that
// grants the others. The credential and Secret exist with no match
// too, so a client can start before the first Buckety does.
func (r *Reconciler) reconcileSelector(ctx context.Context, req ctrl.Request, access *bucketyv1.BucketyAccess) (ctrl.Result, error) {
	backend, backendOK := r.Config.Lookup(access.Spec.Backend)

	if !access.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(access, bucketyv1.FinalizerCleanup) {
			return ctrl.Result{}, nil
		}
		if !backendOK && access.Status.PrincipalRevocable {
			return r.blockDeletion(ctx, access, fmt.Sprintf("backend %q is not registered in buckety-controller.yaml; restore it to let this BucketyAccess go", access.Spec.Backend))
		}
		if backendOK {
			if err := backend.Driver.RevokeAccess(ctx, access.Status.Principal); err != nil {
				log.FromContext(ctx).Error(err, "RevokeAccess failed")
				return ctrl.Result{}, err
			}
		}
		controllerutil.RemoveFinalizer(access, bucketyv1.FinalizerCleanup)
		return ctrl.Result{}, r.Update(ctx, access)
	}

	if !controllerutil.ContainsFinalizer(access, bucketyv1.FinalizerCleanup) {
		patch := client.MergeFrom(access.DeepCopy())
		controllerutil.AddFinalizer(access, bucketyv1.FinalizerCleanup)
		return ctrl.Result{}, r.Patch(ctx, access, patch)
	}
	base := access.DeepCopy()

	if !backendOK {
		r.surface(access, base, "Ready", metav1.ConditionFalse, "BackendUnavailable",
			fmt.Sprintf("backend %q is not registered in buckety-controller.yaml", access.Spec.Backend), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, access, base)
	}
	if !registry.SupportsSelector(backend.Driver) {
		r.surface(access, base, "Ready", metav1.ConditionFalse, "InvalidSpec",
			fmt.Sprintf("backend %q (driver %q) does not support spec.bucketySelector", backend.Name, backend.Driver.Name()), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, access, base)
	}
	sel, err := sharing.Selector(access)
	if err != nil {
		r.surface(access, base, "Ready", metav1.ConditionFalse, "InvalidSpec", err.Error(), corev1.EventTypeWarning)
		return ctrl.Result{}, r.patchStatus(ctx, access, base)
	}

	var list bucketyv1.BucketyList
	if err := r.List(ctx, &list, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return ctrl.Result{}, err
	}
	nsLabels, err := r.namespaceLabels(ctx, access.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	grants, excluded, err := r.match(ctx, access, backend, list.Items, nsLabels)
	if err != nil {
		return ctrl.Result{}, err
	}
	access.Status.Excluded = excluded
	setExcludedCondition(access, excluded)

	names := make([]string, 0, len(grants))
	seen := map[string]bool{}
	for _, g := range grants {
		if !seen[g.Resource] {
			seen[g.Resource] = true
			names = append(names, g.Resource)
		}
	}
	sort.Strings(names)
	return r.grant(ctx, req, access, base, backend, registry.GrantRequest{
		BySelector:   true,
		BucketyNames: names,
	}, grants)
}

// match sorts the Bucketies the selector matched into grants and
// exclusions, both ordered by namespace and name. A Buckety is
// granted when it is on the access's backend, admits the access
// (sharing.Admits), has its backend resource name, is allowed that
// name in its namespace, and is Ready or was granted before: a
// Buckety that turns Ready=False for a moment keeps its grant, and a
// new one is granted once its resource exists.
func (r *Reconciler) match(ctx context.Context, access *bucketyv1.BucketyAccess, backend config.Backend, items []bucketyv1.Buckety, nsLabels map[string]string) ([]bucketyv1.Grant, []bucketyv1.Exclusion, error) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})
	var grants []bucketyv1.Grant
	var excluded []bucketyv1.Exclusion
	role := sharing.Role(access)
	for i := range items {
		bky := &items[i]
		reason, err := r.exclusion(ctx, access, backend, bky, nsLabels, role)
		if err != nil {
			return nil, nil, err
		}
		if reason != "" {
			excluded = append(excluded, bucketyv1.Exclusion{Namespace: bky.Namespace, Name: bky.Name, Reason: reason})
			continue
		}
		grants = append(grants, bucketyv1.Grant{Namespace: bky.Namespace, Name: bky.Name, Resource: bky.Status.BackendResourceName})
	}
	return grants, excluded, nil
}

// exclusion is why bky is not granted to access, or "" when it is.
func (r *Reconciler) exclusion(ctx context.Context, access *bucketyv1.BucketyAccess, backend config.Backend, bky *bucketyv1.Buckety, nsLabels map[string]string, role bucketyv1.Role) (string, error) {
	backendName := bky.Status.Backend
	if backendName == "" {
		backendName = bky.Spec.Backend
	}
	switch {
	case !bky.DeletionTimestamp.IsZero():
		return excludedDeleting, nil
	case backendName != backend.Name:
		return excludedOtherBackend, nil
	case !sharing.Admits(bky, access.Namespace, nsLabels, role):
		return excludedNotShared, nil
	case bky.Status.BackendResourceName == "":
		return excludedNotProvisioned, nil
	case meta.IsStatusConditionTrue(bky.Status.Conditions, "NameNotAllowed"):
		return excludedNameNotAllowed, nil
	}
	if backend.RestrictsNames() {
		notAllowed, err := r.nameNotAllowed(ctx, backend, bky)
		if err != nil {
			return "", err
		}
		if notAllowed != nil {
			return excludedNameNotAllowed, nil
		}
	}
	if !isReady(bky) && !sharing.Granted(access, bky.Namespace, bky.Name) {
		return excludedNotReady, nil
	}
	return "", nil
}

// setExcludedCondition summarises status.excluded as the condition
// Excluded.
func setExcludedCondition(access *bucketyv1.BucketyAccess, excluded []bucketyv1.Exclusion) {
	if len(excluded) == 0 {
		status.Set(&access.Status.Conditions, "Excluded", metav1.ConditionFalse, "AllGranted",
			"every Buckety the selector matches is granted", access.Generation)
		return
	}
	parts := make([]string, 0, maxExcludedInMessage)
	for i, e := range excluded {
		if i == maxExcludedInMessage {
			parts = append(parts, fmt.Sprintf("and %d more", len(excluded)-maxExcludedInMessage))
			break
		}
		parts = append(parts, fmt.Sprintf("%s/%s: %s", e.Namespace, e.Name, e.Reason))
	}
	reason := excluded[0].Reason
	for _, e := range excluded[1:] {
		if e.Reason != reason {
			reason = "Several"
			break
		}
	}
	status.Set(&access.Status.Conditions, "Excluded", metav1.ConditionTrue, reason,
		fmt.Sprintf("%d matched Bucketies are not granted (status.excluded): %s", len(excluded), strings.Join(parts, "; ")),
		access.Generation)
}

// namespaceLabels returns the labels of the Namespace name.
func (r *Reconciler) namespaceLabels(ctx context.Context, name string) (map[string]string, error) {
	var ns corev1.Namespace
	if err := r.get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		return nil, err
	}
	return ns.Labels, nil
}

// get reads key from the cache, and from the API server when the
// cache does not have it.
func (r *Reconciler) get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	err := r.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) && r.Live != nil {
		err = r.Live.Get(ctx, key, obj)
	}
	return err
}
