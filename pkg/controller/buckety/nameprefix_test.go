package buckety

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
)

// allowed-name-prefixes: a Buckety whose name its namespace may no
// longer use is paused with NameNotAllowed, its backend resource is
// neither ensured nor, under retentionPolicy=Delete, deleted.
func TestNameOutsideAllowedPrefixes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "keycloak",
		Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "keycloak-events."},
	}}
	fresh := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "keycloak", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketySpec{Backend: "be", Name: "site-x.operations"},
	}
	stamped := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "keycloak", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketySpec{Backend: "be", Name: "keycloak-events.001", RetentionPolicy: bucketyv1.RetentionDelete},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns, fresh, stamped).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	drv := &provisioningDriver{}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: drv, AllowedNamePrefixes: []string{"site-${namespace}."}},
	}}}
	reconcileAndGet := func(name string) bucketyv1.Buckety {
		t.Helper()
		key := types.NamespacedName{Namespace: "keycloak", Name: name}
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
		var got bucketyv1.Buckety
		if err := cl.Get(ctx, key, &got); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return got
	}

	got := reconcileAndGet("other")
	if c := meta.FindStatusCondition(got.Status.Conditions, "NameNotAllowed"); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("first reconcile outside the prefixes: %+v", got.Status.Conditions)
	}
	if got.Status.BackendResourceName != "" || drv.ensures != 0 {
		t.Errorf("a name outside the prefixes was claimed (%q) or ensured (%d)", got.Status.BackendResourceName, drv.ensures)
	}

	got = reconcileAndGet("events")
	if got.Status.BackendResourceName != "keycloak-events.001" || !meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") || drv.ensures != 1 {
		t.Fatalf("annotated prefix: %+v ensures=%d", got.Status, drv.ensures)
	}

	// The annotation is withdrawn.
	ns.Annotations = nil
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	got = reconcileAndGet("events")
	if meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") || !meta.IsStatusConditionTrue(got.Status.Conditions, "NameNotAllowed") || drv.ensures != 1 {
		t.Errorf("after the annotation was withdrawn: %+v ensures=%d", got.Status.Conditions, drv.ensures)
	}

	// Restored: the paused Buckety resumes.
	ns.Annotations = map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "keycloak-events."}
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	got = reconcileAndGet("events")
	if meta.FindStatusCondition(got.Status.Conditions, "NameNotAllowed") != nil || !meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") || drv.ensures != 2 {
		t.Errorf("after the annotation was restored: %+v ensures=%d", got.Status.Conditions, drv.ensures)
	}

	// Withdrawn again, then deleted under retentionPolicy=Delete:
	// retained.
	ns.Annotations = nil
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	got = reconcileAndGet("events")
	if !meta.IsStatusConditionTrue(got.Status.Conditions, "NameNotAllowed") {
		t.Fatalf("withdrawn again: %+v", got.Status.Conditions)
	}
	if err := cl.Delete(ctx, &got); err != nil {
		t.Fatal(err)
	}
	got = reconcileAndGet("events")
	if drv.deletes != 0 {
		t.Errorf("DeleteBuckety ran for a name outside the prefixes")
	}
	if got.Name != "" {
		t.Errorf("finalizer kept: %+v", got.Finalizers)
	}

	// A cache that lags the annotation: the live read confirms
	// before pausing.
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "keycloak",
		Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "site-x."},
	}}).Build()
	r.Live = live
	got = reconcileAndGet("other")
	if meta.FindStatusCondition(got.Status.Conditions, "NameNotAllowed") != nil || got.Status.BackendResourceName != "site-x.operations" {
		t.Errorf("allowed by the live Namespace: %+v", got.Status)
	}
}

// The deletion path reads the Namespace live: a withdrawal the cache
// has not seen yet must not let retentionPolicy=Delete delete a
// resource the namespace may no longer use.
func TestDeleteReadsNamePrefixesLive(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cached := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "t1",
		Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared."},
	}}
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "t1", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketySpec{Backend: "be", Name: "shared.events", RetentionPolicy: bucketyv1.RetentionDelete},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cached, bky).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	drv := &provisioningDriver{}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: drv, AllowedNamePrefixes: []string{"site-${namespace}."}},
	}}}
	key := types.NamespacedName{Namespace: "t1", Name: "events"}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var got bucketyv1.Buckety
	if err := cl.Get(ctx, key, &got); err != nil || got.Status.BackendResourceName != "shared.events" {
		t.Fatalf("not stamped: %+v %v", got.Status, err)
	}

	// Withdrawn on the API server; the cache still has it.
	r.Live = liveNamespace{Client: cl, ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "t1"}}}
	if err := cl.Delete(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if drv.deletes != 0 {
		t.Error("DeleteBuckety ran on a withdrawal only the API server had")
	}
	if err := cl.Get(ctx, key, &got); !apierrors.IsNotFound(err) {
		t.Errorf("finalizer kept: %v", err)
	}
}

// liveNamespace is an API server view with a newer Namespace than
// the cache, and otherwise the same objects.
type liveNamespace struct {
	client.Client
	ns *corev1.Namespace
}

func (l liveNamespace) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if ns, ok := obj.(*corev1.Namespace); ok && key.Name == l.ns.Name {
		l.ns.DeepCopyInto(ns)
		return nil
	}
	return l.Client.Get(ctx, key, obj, opts...)
}
