package webhook

import (
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

func labelledNamespace(name string, labels map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// sharedTopic is a Buckety in platform, sharing with namespaces
// labelled tenant=true as Reader and with the namespace idp as
// Writer.
func sharedTopic() *bucketyv1.Buckety {
	b := topic("platform", "events", "platform.events.001")
	b.Spec.SharedWith = []bucketyv1.SharedWith{
		{NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "true"}}, Roles: []bucketyv1.Role{bucketyv1.RoleReader}},
		{NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: "idp"}}, Roles: []bucketyv1.Role{bucketyv1.RoleWriter}},
	}
	return b
}

func crossAccess(ns, name string, role bucketyv1.Role, params map[string]string) *bucketyv1.BucketyAccess {
	a := access(ns, name, "events", role, params)
	a.Spec.BucketyRef.Namespace = "platform"
	return a
}

func TestCrossNamespaceRefAdmittedBySharedWith(t *testing.T) {
	v := scopedValidator(t,
		sharedTopic(),
		labelledNamespace("site-a", map[string]string{"tenant": "true"}),
		labelledNamespace("site-b", nil),
		labelledNamespace("idp", nil),
	)
	reader := func(ns string) *bucketyv1.BucketyAccess {
		return crossAccess(ns, "events-reader", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": ns + ".events-reader"})
	}
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create, reader("site-a"), nil))
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, reader("site-b"), nil),
		`Buckety platform/events does not share with namespace "site-b" as Reader`)
	// The role must be listed for the namespace.
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		crossAccess("site-a", "events-writer", bucketyv1.RoleWriter, nil), nil), `as Writer`)
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		crossAccess("idp", "events-writer", bucketyv1.RoleWriter, nil), nil))
	// The driver still validates: a Reader needs its own namespace's
	// group prefix.
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		crossAccess("site-a", "r", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "platform.r"}), nil), "must start with the access's namespace")
	// A role change is checked again.
	admitted := reader("site-a")
	toRW := admitted.DeepCopy()
	toRW.Spec.Role = bucketyv1.RoleReadWrite
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Update, toRW, admitted), "as ReadWrite")
	// A Buckety that does not exist yet: the reconciler decides.
	later := crossAccess("site-b", "r", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "site-b.r"})
	later.Spec.BucketyRef.Name = "later"
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create, later, nil))
}

// The implicit label and a controller reference do not let an access
// in another namespace past sharedWith.
func TestImplicitLabelNoBypass(t *testing.T) {
	v := scopedValidator(t, sharedTopic(), labelledNamespace("site-b", nil))
	a := crossAccess("site-b", "events", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "site-b.events"})
	a.Labels = map[string]string{bucketyv1.LabelImplicit: "true"}
	a.OwnerReferences = []metav1.OwnerReference{ownedBy("events")}
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, a, nil), "does not share")
}

// A sharedWith entry or a namespace label applied together with the
// access: the cache denies, the API server admits.
func TestCrossNamespaceRefConfirmedLive(t *testing.T) {
	stale := topic("platform", "events", "platform.events.001")
	v := scopedValidator(t, stale, labelledNamespace("site-a", nil))
	v.Live = scopedValidator(t, sharedTopic(), labelledNamespace("site-a", map[string]string{"tenant": "true"})).Reader
	a := crossAccess("site-a", "events-reader", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "site-a.events-reader"})
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create, a, nil))
	v.Live = nil
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, a, nil), "does not share")
}

func TestSharedWithValidated(t *testing.T) {
	v := scopedValidator(t, namespace("platform", "platform."))
	b := topic("platform", "events", "platform.events.001")
	b.Spec.SharedWith = []bucketyv1.SharedWith{{Roles: []bucketyv1.Role{bucketyv1.RoleReader}}}
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, b, nil), "spec.sharedWith[0].namespaceSelector: must not be empty")
	b.Spec.SharedWith[0].NamespaceSelector.MatchLabels = map[string]string{"tenant": "true"}
	b.Spec.SharedWith[0].Roles = nil
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, b, nil), "at least one role")
	b.Spec.SharedWith[0].Roles = []bucketyv1.Role{bucketyv1.RoleReader}
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, b, nil))
	// Checked on update too, even with the backend gone.
	broken := b.DeepCopy()
	broken.Spec.Backend = "gone"
	broken.Spec.SharedWith[0].Roles = []bucketyv1.Role{"Owner"}
	wantDenied(t, review(t, v, "Buckety", admissionv1.Update, broken, b), `unknown role "Owner"`)
}

// singleResource is a driver without SupportsSelector.
type singleResource struct{ registry.Driver }

func (singleResource) Name() string { return "single" }

func selectorAccess(ns, name, backend string, role bucketyv1.Role, sel *metav1.LabelSelector, params map[string]string) *bucketyv1.BucketyAccess {
	return &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: sel, Backend: backend, CredentialsSecretName: name, Role: role, Parameters: params,
		},
	}
}

func TestSelectorAccess(t *testing.T) {
	v := scopedValidator(t)
	v.Config.Backends["db"] = config.Backend{Name: "db", Driver: singleResource{}}
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"example.com/grant": "user-states"}}

	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "stream", bucketyv1.RoleWriter, sel, nil), nil))
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "", bucketyv1.RoleWriter, sel, nil), nil), "spec.backend is required")
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "nope", bucketyv1.RoleWriter, sel, nil), nil), `spec.backend "nope" is not registered`)
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "db", bucketyv1.RoleWriter, sel, nil), nil), "grants one principal only one resource")
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "stream", bucketyv1.RoleWriter, &metav1.LabelSelector{}, nil), nil), "spec.bucketySelector: must not be empty")
	// The driver's access rules hold as for any access.
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		selectorAccess("idp", "user-states", "stream", bucketyv1.RoleReader, sel, nil), nil), "consumerGroupPrefix is required")
	both := selectorAccess("idp", "user-states", "stream", bucketyv1.RoleWriter, sel, nil)
	both.Spec.BucketyRef = bucketyv1.BucketyRef{Name: "events"}
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, both, nil), "not both")
	ref := access("idp", "r", "events", bucketyv1.RoleWriter, nil)
	ref.Spec.Backend = "stream"
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, ref, nil), "spec.backend is only for spec.bucketySelector")

	// A changed selector is validated; an unchanged access with its
	// backend gone stays updatable.
	ok := selectorAccess("idp", "user-states", "stream", bucketyv1.RoleWriter, sel, nil)
	emptied := ok.DeepCopy()
	emptied.Spec.BucketySelector = &metav1.LabelSelector{}
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Update, emptied, ok), "must not be empty")
	gone := selectorAccess("idp", "user-states", "gone", bucketyv1.RoleWriter, sel, nil)
	labelled := gone.DeepCopy()
	labelled.Labels = map[string]string{"x": "y"}
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Update, labelled, gone))
}
