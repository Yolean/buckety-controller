package buckety

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
)

// An access in another namespace blocks the deletion of the Buckety
// it names, like one in the Buckety's own namespace; an access with
// bucketySelector does not, and neither does an access in the
// Buckety's namespace that names a same-named Buckety elsewhere.
func TestDeleteBlockedByCrossNamespaceAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "platform", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketySpec{Backend: "be", RetentionPolicy: bucketyv1.RetentionRetain},
	}
	cross := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "events-reader", Namespace: "site-a"},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "platform"},
			CredentialsSecretName: "events-reader",
		},
	}
	elsewhere := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "other-events", Namespace: "platform"},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "site-a"},
			CredentialsSecretName: "other-events",
		},
	}
	selector := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "all", Namespace: "idp"},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}, Backend: "be",
			CredentialsSecretName: "all",
		},
		Status: bucketyv1.BucketyAccessStatus{Grants: []bucketyv1.Grant{{Namespace: "platform", Name: "events", Resource: "platform.events"}}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(bky, cross, elsewhere, selector).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{}}}

	if reqs := r.accessToBuckety(ctx, cross); len(reqs) != 1 || reqs[0].NamespacedName != (types.NamespacedName{Namespace: "platform", Name: "events"}) {
		t.Errorf("access watch maps a cross-namespace access to %v", reqs)
	}
	if reqs := r.accessToBuckety(ctx, selector); len(reqs) != 0 {
		t.Errorf("access watch maps a selector access to %v", reqs)
	}

	if err := cl.Delete(ctx, bky); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: "platform", Name: "events"}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var got bucketyv1.Buckety
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatalf("released with an access in another namespace: %v", err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "BlockedByAccesses")
	if c == nil || c.Message != "waiting on BucketyAccess: site-a/events-reader" {
		t.Errorf("BlockedByAccesses %+v", c)
	}

	if err := cl.Delete(ctx, cross); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, &got); !apierrors.IsNotFound(err) {
		t.Errorf("not released once the cross-namespace access was gone: %v %+v", err, got.Status.Conditions)
	}
}

// A defaultAccess is replaced by an explicit access in the Buckety's
// own namespace only: another namespace's access to a shared Buckety
// leaves it alone.
func TestImplicitAccessKeptBesideForeignAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "platform", UID: "uid-b"},
		Spec: bucketyv1.BucketySpec{
			Backend:       "be",
			DefaultAccess: &bucketyv1.DefaultAccess{Role: bucketyv1.RoleWriter, CredentialsSecretName: "events-topic"},
		},
	}
	cross := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "events-reader", Namespace: "site-a"},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "platform"},
			CredentialsSecretName: "events-reader",
		},
	}
	elsewhere := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "other-events", Namespace: "platform"},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "site-a"},
			CredentialsSecretName: "other-events",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bky, cross, elsewhere).Build()
	r := &Reconciler{Client: cl, Scheme: scheme}
	if err := r.reconcileImplicitAccess(ctx, bky); err != nil {
		t.Fatal(err)
	}
	var implicit bucketyv1.BucketyAccess
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "platform", Name: "events"}, &implicit); err != nil {
		t.Fatalf("implicit access not created beside foreign accesses: %v", err)
	}
	if implicit.Labels[bucketyv1.LabelImplicit] != "true" || !strings.HasPrefix(implicit.Spec.CredentialsSecretName, "events-topic") {
		t.Errorf("implicit access %+v", implicit)
	}
}

// The implicit label is anyone's to set. An access carrying it that
// is not the Buckety's own (in its namespace, controlled by it)
// blocks deletion like any other access and is not deleted by the
// Buckety's teardown; the Buckety's own implicit access is, once
// nothing else blocks.
func TestImplicitLabelDoesNotUnblockDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "platform", UID: "uid-b", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketySpec{Backend: "be", RetentionPolicy: bucketyv1.RetentionRetain},
	}
	labelled := func(ns, name string) *bucketyv1.BucketyAccess {
		a := &bucketyv1.BucketyAccess{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: ns,
				Labels:     map[string]string{bucketyv1.LabelImplicit: "true"},
				Finalizers: []string{bucketyv1.FinalizerCleanup},
			},
			Spec: bucketyv1.BucketyAccessSpec{
				BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "platform"},
				CredentialsSecretName: name,
			},
		}
		return a
	}
	foreign := labelled("site-a", "events")
	foreign.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: bucketyv1.GroupVersion.String(), Kind: "Buckety", Name: "events", UID: "uid-b", Controller: ptr.To(true),
	}}
	unowned := labelled("platform", "events-copy")
	unowned.Spec.BucketyRef.Namespace = ""
	own := labelled("platform", "events")
	own.Spec.BucketyRef.Namespace = ""
	if err := controllerutil.SetControllerReference(bky, own, scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(bky, foreign, unowned, own).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{}}}
	if err := cl.Delete(ctx, bky); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: "platform", Name: "events"}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var got bucketyv1.Buckety
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatalf("released with labelled accesses that are not its own: %v", err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "BlockedByAccesses")
	if c == nil || !strings.Contains(c.Message, "site-a/events") || !strings.Contains(c.Message, "events-copy") {
		t.Errorf("BlockedByAccesses %+v", c)
	}
	for _, a := range []*bucketyv1.BucketyAccess{foreign, unowned} {
		var acc bucketyv1.BucketyAccess
		if err := cl.Get(ctx, client.ObjectKeyFromObject(a), &acc); err != nil || !acc.DeletionTimestamp.IsZero() {
			t.Errorf("%s/%s deleted by the Buckety's teardown: %v", a.Namespace, a.Name, err)
		}
	}

	// Once they are gone, the teardown deletes its own implicit
	// access.
	for _, a := range []*bucketyv1.BucketyAccess{foreign, unowned} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(a), a); err != nil {
			t.Fatal(err)
		}
		a.Finalizers = nil
		if err := cl.Update(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := cl.Delete(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var acc bucketyv1.BucketyAccess
	if err := cl.Get(ctx, client.ObjectKeyFromObject(own), &acc); err != nil || acc.DeletionTimestamp.IsZero() {
		t.Errorf("own implicit access not deleted: %v", err)
	}
}

// An access in the Buckety's namespace that carries the implicit
// label without the Buckety's controller reference is an explicit
// access: no implicit access is created beside it, and it is neither
// updated to defaultAccess's role nor reclaimed when defaultAccess
// goes, as the Buckety's own implicit access would be.
func TestLabelOnlyAccessIsExplicit(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "platform", UID: "uid-b"},
		Spec: bucketyv1.BucketySpec{
			Backend:       "be",
			DefaultAccess: &bucketyv1.DefaultAccess{Role: bucketyv1.RoleWriter, CredentialsSecretName: "events-topic"},
		},
	}
	labelOnly := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name: "events", Namespace: "platform",
			Labels: map[string]string{bucketyv1.LabelImplicit: "true"},
		},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events"},
			CredentialsSecretName: "events-topic",
			Role:                  bucketyv1.RoleReader,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bky, labelOnly).Build()
	r := &Reconciler{Client: cl, Scheme: scheme}
	key := types.NamespacedName{Namespace: "platform", Name: "events"}
	unchanged := func(step string) {
		t.Helper()
		var got bucketyv1.BucketyAccess
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatalf("%s: label-only access gone: %v", step, err)
		}
		if got.Spec.Role != bucketyv1.RoleReader || got.ResourceVersion != labelOnly.ResourceVersion || !got.DeletionTimestamp.IsZero() {
			t.Errorf("%s: label-only access changed: role %s, resourceVersion %s -> %s", step, got.Spec.Role, labelOnly.ResourceVersion, got.ResourceVersion)
		}
		var list bucketyv1.BucketyAccessList
		if err := cl.List(ctx, &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 1 {
			t.Errorf("%s: %d accesses, want the label-only one alone", step, len(list.Items))
		}
	}
	if err := cl.Get(ctx, key, labelOnly); err != nil {
		t.Fatal(err)
	}

	if err := r.reconcileImplicitAccess(ctx, bky); err != nil {
		t.Fatal(err)
	}
	unchanged("defaultAccess with another role")

	bky.Spec.DefaultAccess = nil
	if err := r.reconcileImplicitAccess(ctx, bky); err != nil {
		t.Fatal(err)
	}
	unchanged("defaultAccess removed")
}
