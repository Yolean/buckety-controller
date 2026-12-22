// Package webhook implements the single validating admission
// webhook for Buckety + BucketyAccess. SPEC §Non-goals says no
// cross-resource invariants; this webhook focuses on per-resource
// parameter validation and naming-template resolution. It reads
// other objects: a BucketyAccess's Buckety, to find the driver that
// validates the access and, in another namespace, whether its
// sharedWith admits the access; the access's Namespace, for the
// labels sharedWith selects on; and a Buckety's Namespace, for the
// name prefixes it may use. They come from the manager's cache, and
// from the API server when the cache lacks the object or its answer
// would deny (Validator.Live).
//
// CRD-level CEL handles immutability of spec.backend / spec.name /
// bucketyRef / credentialsSecretName, so the webhook does not
// duplicate those checks.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/sharing"
)

// Validator is the single handler the controller registers at
// /validate. It dispatches by request Kind.
type Validator struct {
	Config *config.Loaded
	// Reader reads Bucketies and Namespaces: the manager's cached
	// client. Namespaces are read only for backends with
	// allowedNamePrefixes. nil skips the checks that need it
	// (tests).
	Reader client.Reader
	// Live reads from the API server, for what the cache may not
	// have yet when objects are applied together: a NotFound, and a
	// Namespace whose cached annotations deny a name. nil leaves the
	// cache's answer (tests).
	Live client.Reader
}

// get reads key from the cache, and from the API server when the
// cache does not have it.
func (v *Validator) get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	err := v.Reader.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) && v.Live != nil {
		err = v.Live.Get(ctx, key, obj)
	}
	return err
}

// Register installs the handler at /validate on the manager's
// webhook server. The kustomize base's
// ValidatingWebhookConfiguration points at that path.
func (v *Validator) Register(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register("/validate", &admission.Webhook{Handler: v})
}

// Handle is the controller-runtime admission.Handler entry point.
func (v *Validator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Kind.Kind {
	case "Buckety":
		return v.validateBuckety(ctx, req)
	case "BucketyAccess":
		return v.validateAccess(ctx, req)
	default:
		return admission.Errored(http.StatusBadRequest,
			fmt.Errorf("unsupported kind %q", req.Kind.Kind))
	}
}

func (v *Validator) validateBuckety(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation == admissionv1.Delete {
		return admission.Allowed("")
	}
	var bky bucketyv1.Buckety
	if err := json.Unmarshal(req.Object.Raw, &bky); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if !bky.DeletionTimestamp.IsZero() {
		// The controller's finalizer removal on an object that is
		// going away; a check failing now would only wedge it.
		return admission.Allowed("")
	}
	var old *bucketyv1.Buckety
	if req.Operation == admissionv1.Update && len(req.OldObject.Raw) > 0 {
		old = &bucketyv1.Buckety{}
		if err := json.Unmarshal(req.OldObject.Raw, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}

	// Backend-independent, so checked before the backend lookup
	// that lets an UPDATE through without one.
	if err := sharing.ValidateSharedWith(bky.Spec.SharedWith); err != nil {
		return admission.Denied(err.Error())
	}

	backend, ok := v.Config.Lookup(bky.Spec.Backend)
	if !ok {
		// On UPDATE the backend may have been renamed away after
		// admission; spec.backend is immutable so we cannot
		// reject the patch here without orphaning the resource
		// (no way to clean it up, no way to fix the spec). The
		// reconciler surfaces BackendUnavailable on the status;
		// admission only enforces this on CREATE.
		if req.Operation == admissionv1.Create {
			return admission.Denied(fmt.Sprintf("spec.backend %q is not registered in buckety-controller.yaml", bky.Spec.Backend))
		}
		return admission.Allowed("backend missing but resource pre-exists; reconciler will surface BackendUnavailable")
	}

	// Template resolution and driver name rules are checked only
	// until the resolved name is frozen in status (first reconcile).
	// After that, label mutations that would change a hypothetical
	// re-resolution are irrelevant: status.backendResourceName is
	// sticky and admission must not reject unrelated updates.
	if bky.Status.BackendResourceName == "" {
		resolved, err := backend.ResolveName(bky.Spec.Name, bky.Name, bky.Namespace, bky.Labels)
		if err != nil {
			return admission.Denied(fmt.Sprintf("spec.name: %v", err))
		}
		if err := backend.Driver.ValidateResourceName(resolved); err != nil {
			return admission.Denied(fmt.Sprintf("spec.name: resolves to %q: %v", resolved, err))
		}
		if backend.RestrictsNames() {
			if err := v.checkName(ctx, backend, resolved, bky.Namespace); err != nil {
				if errors.Is(err, errReadNamespace) {
					return admission.Errored(http.StatusInternalServerError, err)
				}
				return admission.Denied(fmt.Sprintf("spec.name: resolves to %v", err))
			}
		}
	}

	// Merged + resolved views (config.Backend.ResolvedParameters):
	// driver-declared templated keys resolve against immutable
	// inputs only (name/namespace/backend defaults), so admission
	// and the reconciler agree on the resolved value and label
	// mutations cannot change it.
	params, err := backend.ResolvedParameters(bky.Name, bky.Namespace, bky.Spec.Parameters)
	if err != nil {
		return admission.Denied(fmt.Sprintf("spec.parameters: %v", err))
	}

	var warnings []string
	if old != nil {
		// Merged views on both sides: dropping a CR key that a
		// backend default also defines falls back to the default
		// value, and that transition must pass immutability too.
		oldParams, err := backend.ResolvedParameters(old.Name, old.Namespace, old.Spec.Parameters)
		if err != nil {
			// The stored object no longer resolves (a backend
			// default it references was removed); comparing against
			// the raw view still enforces immutability of the
			// literal values without dead-ending every update.
			oldParams = backend.EffectiveParameters(old.Spec.Parameters)
		}
		if err := backend.Driver.ValidateUpdateParameters(oldParams, params); err != nil {
			return admission.Denied(fmt.Sprintf("spec.parameters: %v", err))
		}
		warnings = append(warnings, registry.UpdateWarnings(backend.Driver, oldParams, params)...)
		if removed := removedConfigKeys(oldParams, params); len(removed) > 0 {
			msg := fmt.Sprintf("spec.parameters: %s removed; the backend keeps the value last applied, which buckety no longer manages (pass-through config.* keys are not reverted)", strings.Join(removed, ", "))
			warnings = append(warnings, msg)
			// kubectl diff and --dry-run=server are not applies.
			if req.DryRun == nil || !*req.DryRun {
				logf.FromContext(ctx).Info(msg, "namespace", bky.Namespace, "buckety", bky.Name, "removed", removed)
			}
		}
	} else if err := backend.Driver.ValidateParameters(params); err != nil {
		return admission.Denied(fmt.Sprintf("spec.parameters: %v", err))
	}
	if err := registry.CheckRequiredParameters(backend.Driver, params); err != nil {
		return admission.Denied(fmt.Sprintf("spec.parameters: %v", err))
	}

	// defaultAccess shape: enforce non-empty Secret name.
	if da := bky.Spec.DefaultAccess; da != nil {
		if da.CredentialsSecretName == "" {
			return admission.Denied("spec.defaultAccess.credentialsSecretName is required when defaultAccess is set")
		}
		// The implicit access is validated like any access, so that a
		// role it cannot be granted (kadm with per-access credentials
		// needs a consumerGroupPrefix for Reader and ReadWrite, and
		// defaultAccess carries no parameters) fails the apply instead
		// of the access. Only when defaultAccess changes: an existing
		// Buckety must stay updatable when the backend's rules change.
		if old == nil || !equality.Semantic.DeepEqual(old.Spec.DefaultAccess, da) {
			role := da.Role
			if role == "" {
				role = bucketyv1.RoleReadWrite
			}
			if err := registry.ValidateAccess(backend.Driver, registry.AccessRequest{
				Namespace: bky.Namespace, Name: bky.Name, Role: string(role),
			}); err != nil {
				return admission.Denied(fmt.Sprintf("spec.defaultAccess: %v; defaultAccess carries no parameters, so use an explicit BucketyAccess", err))
			}
		}
	}

	return admission.Allowed("").WithWarnings(warnings...)
}

// removedConfigKeys returns the pass-through config.* keys (SPEC
// "Parameters", category 2) that oldParams has and newParams does
// not, sorted. Both are merged views, so a key that falls back to a
// backend default is not removed. Drivers do not revert such a key:
// an omitted parameter means "pass nothing", and what the backend
// does with a deleted override (its default, a broker-level value,
// whatever the server version decides) is not something the
// controller can predict. The value last applied stays in place,
// unmanaged, so the apply that drops it gets a warning instead.
func removedConfigKeys(oldParams, newParams map[string]string) []string {
	var removed []string
	for k := range oldParams {
		if _, ok := newParams[k]; !ok && strings.HasPrefix(k, "config.") {
			removed = append(removed, k)
		}
	}
	sort.Strings(removed)
	return removed
}

func (v *Validator) validateAccess(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation == admissionv1.Delete {
		return admission.Allowed("")
	}
	var access bucketyv1.BucketyAccess
	if err := json.Unmarshal(req.Object.Raw, &access); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if !access.DeletionTimestamp.IsZero() {
		// The finalizer removal after revocation; see validateBuckety.
		return admission.Allowed("")
	}
	if access.Spec.CredentialsSecretName == "" {
		return admission.Denied("spec.credentialsSecretName is required")
	}
	if sharing.Selects(&access) {
		if access.Spec.BucketyRef.Name != "" || access.Spec.BucketyRef.Namespace != "" {
			return admission.Denied("set either spec.bucketyRef or spec.bucketySelector, not both")
		}
		if access.Spec.Backend == "" {
			return admission.Denied("spec.backend is required with spec.bucketySelector: one credential belongs to one backend")
		}
		if _, err := sharing.Selector(&access); err != nil {
			return admission.Denied(err.Error())
		}
	} else {
		if access.Spec.BucketyRef.Name == "" {
			return admission.Denied("spec.bucketyRef.name is required")
		}
		if access.Spec.Backend != "" {
			return admission.Denied("spec.backend is only for spec.bucketySelector; a bucketyRef access uses its Buckety's backend")
		}
	}
	if req.Operation == admissionv1.Update && len(req.OldObject.Raw) > 0 {
		var old bucketyv1.BucketyAccess
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		if old.Spec.Role == access.Spec.Role && equality.Semantic.DeepEqual(old.Spec.Parameters, access.Spec.Parameters) &&
			equality.Semantic.DeepEqual(old.Spec.BucketySelector, access.Spec.BucketySelector) {
			// Nothing the driver or sharedWith decides on changed:
			// finalizer and label updates stay possible when the
			// rules changed.
			return admission.Allowed("")
		}
	}
	if sharing.Selects(&access) {
		return v.validateSelectorAccess(&access, req.Operation)
	}
	// The driver validates the access once its Buckety exists. The
	// Buckety may legitimately not exist yet (applied together, or
	// later); the reconciler validates again before every grant, so
	// this is early feedback, not the only check. Role enum is
	// enforced by the CRD schema.
	if v.Reader == nil {
		return admission.Allowed("")
	}
	if sharing.ClaimsImplicit(&access) {
		// The controller's own write of a defaultAccess, validated with
		// its Buckety. A defaultAccess admitted under earlier rules
		// must not loop on denied creates: its reconciler surfaces
		// InvalidParameters on the access instead.
		return admission.Allowed("")
	}
	var bky bucketyv1.Buckety
	if err := v.get(ctx, client.ObjectKey{Namespace: sharing.RefNamespace(&access), Name: access.Spec.BucketyRef.Name}, &bky); err != nil {
		if apierrors.IsNotFound(err) {
			// Not in the API server either (v.get): the Buckety does
			// not exist yet, and the reconciler validates the access
			// before its first grant.
			return admission.Allowed("")
		}
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if bky.Namespace != access.Namespace {
		admitted, err := v.admitted(ctx, &access, &bky)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		if !admitted {
			return admission.Denied(fmt.Sprintf("spec.bucketyRef: Buckety %s/%s does not share with namespace %q as %s; its spec.sharedWith must select the namespace and list the role",
				bky.Namespace, bky.Name, access.Namespace, sharing.Role(&access)))
		}
	}
	backendName := bky.Status.Backend
	if backendName == "" {
		backendName = bky.Spec.Backend
	}
	backend, ok := v.Config.Lookup(backendName)
	if !ok {
		return admission.Allowed("")
	}
	if err := registry.ValidateAccess(backend.Driver, registry.AccessRequest{
		Namespace:  access.Namespace,
		Name:       access.Name,
		Role:       string(access.Spec.Role),
		Parameters: access.Spec.Parameters,
	}); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// validateSelectorAccess validates an access with bucketySelector
// against its backend. The Bucketies it will match need not exist
// yet; which of them admit it is the reconciler's decision, on every
// pass.
func (v *Validator) validateSelectorAccess(access *bucketyv1.BucketyAccess, op admissionv1.Operation) admission.Response {
	backend, ok := v.Config.Lookup(access.Spec.Backend)
	if !ok {
		// As for a Buckety: an existing object stays updatable when
		// its backend is gone, and the reconciler surfaces it.
		if op == admissionv1.Create {
			return admission.Denied(fmt.Sprintf("spec.backend %q is not registered in buckety-controller.yaml", access.Spec.Backend))
		}
		return admission.Allowed("backend missing but resource pre-exists; reconciler will surface BackendUnavailable")
	}
	if !registry.SupportsSelector(backend.Driver) {
		return admission.Denied(fmt.Sprintf("spec.bucketySelector: backend %q (driver %q) grants one principal only one resource", access.Spec.Backend, backend.Driver.Name()))
	}
	if err := registry.ValidateAccess(backend.Driver, registry.AccessRequest{
		Namespace:  access.Namespace,
		Name:       access.Name,
		Role:       string(access.Spec.Role),
		Parameters: access.Spec.Parameters,
	}); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// admitted reports whether bky's sharedWith admits access
// (sharing.Admits). The cache answers an admission; a denial is
// confirmed by live reads of the Namespace and the Buckety, which
// may have been applied together with the access.
func (v *Validator) admitted(ctx context.Context, access *bucketyv1.BucketyAccess, bky *bucketyv1.Buckety) (bool, error) {
	if v.Reader == nil {
		return false, errors.New("no reader for the access's Namespace")
	}
	for i, rd := range []client.Reader{v.Reader, v.Live} {
		if rd == nil {
			break
		}
		var ns corev1.Namespace
		err := rd.Get(ctx, client.ObjectKey{Name: access.Namespace}, &ns)
		if apierrors.IsNotFound(err) && i == 0 && v.Live != nil {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read Namespace %q for sharedWith: %w", access.Namespace, err)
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

// errReadNamespace marks a failure to read the Namespace, as
// opposed to a name it does not allow.
var errReadNamespace = errors.New("read Namespace for its allowed name prefixes")

// checkName checks name against the prefixes namespace may use on
// backend (config.Backend.CheckName). The cache answers an allowed
// name; a denial is confirmed by a live read, since an annotation
// applied together with the Buckety may not have reached the cache.
func (v *Validator) checkName(ctx context.Context, backend config.Backend, name, namespace string) error {
	if v.Reader == nil {
		return fmt.Errorf("%w %q: no reader", errReadNamespace, namespace)
	}
	var denied error
	for i, rd := range []client.Reader{v.Reader, v.Live} {
		if rd == nil {
			break
		}
		var ns corev1.Namespace
		err := rd.Get(ctx, client.ObjectKey{Name: namespace}, &ns)
		// Only the first reader's miss falls through, and then only
		// to a Live; a Namespace absent from every reader is an error.
		if apierrors.IsNotFound(err) && i == 0 && v.Live != nil {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w %q: %v", errReadNamespace, namespace, err)
		}
		if denied = backend.CheckName(name, namespace, ns.Annotations); denied == nil {
			return nil
		}
	}
	return denied
}
