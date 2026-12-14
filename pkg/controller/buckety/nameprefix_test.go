package buckety

import (
	"context"
	"errors"
	"strings"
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
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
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

// The Namespace is not in the cache (applied together with the
// Buckety): the reconciler asks the API server, and decides on its
// answer. A Namespace absent from both is a read error that claims
// nothing.
func TestNamespaceAbsentFromCache(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	newBucketyReconciler := func(name string, live client.Reader) (*Reconciler, client.Client, *provisioningDriver, types.NamespacedName) {
		bky := &bucketyv1.Buckety{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "new-ns", Finalizers: []string{bucketyv1.FinalizerCleanup}},
			Spec:       bucketyv1.BucketySpec{Backend: "be", Name: "shared-events.001"},
		}
		// No Namespace object in the cache.
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bky).
			WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).Build()
		drv := &provisioningDriver{}
		return &Reconciler{Client: cl, Scheme: scheme, Live: live, Config: &config.Loaded{Backends: map[string]config.Backend{
			"be": {Name: "be", Driver: drv, AllowedNamePrefixes: []string{"site-${namespace}."}},
		}}}, cl, drv, types.NamespacedName{Namespace: "new-ns", Name: name}
	}
	liveWith := func(annotations map[string]string) client.Reader {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: "new-ns", Annotations: annotations,
		}}).Build()
	}

	t.Run("allowed by the live Namespace", func(t *testing.T) {
		r, cl, drv, key := newBucketyReconciler("a", liveWith(map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared-events."}))
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var got bucketyv1.Buckety
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.BackendResourceName != "shared-events.001" || drv.ensures != 1 || meta.FindStatusCondition(got.Status.Conditions, "NameNotAllowed") != nil {
			t.Errorf("not claimed: %+v ensures=%d", got.Status, drv.ensures)
		}
	})

	t.Run("denied by the live Namespace", func(t *testing.T) {
		r, cl, drv, key := newBucketyReconciler("b", liveWith(nil))
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var got bucketyv1.Buckety
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		if !meta.IsStatusConditionTrue(got.Status.Conditions, "NameNotAllowed") || got.Status.BackendResourceName != "" || drv.ensures != 0 {
			t.Errorf("claimed a name the live Namespace does not allow: %+v ensures=%d", got.Status, drv.ensures)
		}
	})

	t.Run("absent from the API server too", func(t *testing.T) {
		r, cl, drv, key := newBucketyReconciler("c", fake.NewClientBuilder().WithScheme(scheme).Build())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		if err == nil || !strings.Contains(err.Error(), `read Namespace "new-ns"`) {
			t.Fatalf("err = %v", err)
		}
		var got bucketyv1.Buckety
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.BackendResourceName != "" || drv.ensures != 0 {
			t.Errorf("claimed without a Namespace: %+v ensures=%d", got.Status, drv.ensures)
		}
	})

	t.Run("no live reader", func(t *testing.T) {
		r, _, drv, key := newBucketyReconciler("d", nil)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err == nil {
			t.Error("no error for a Namespace nobody could read")
		}
		if drv.ensures != 0 {
			t.Errorf("ensured without a Namespace: %d", drv.ensures)
		}
	})
}

// failingInspectDriver answers InspectBuckety with an error.
type failingInspectDriver struct{ provisioningDriver }

func (failingInspectDriver) InspectBuckety(context.Context, string) (registry.Inspection, error) {
	return registry.Inspection{}, errors.New("backend unreachable")
}

// A NameNotAllowed condition left from an earlier pass is cleared as
// soon as the name is allowed, before the name is claimed: when the
// inspection fails or the adoption is refused, status must not still
// say the name is not allowed.
func TestNameNotAllowedClearedBeforeClaim(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "t1",
		Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared."},
	}}
	for _, tc := range []struct {
		name       string
		driver     registry.Driver
		wantErr    bool
		wantReason string
	}{
		{"inspection fails", &failingInspectDriver{}, true, "InspectFailed"},
		{"adoption refused", &inspectingDriver{inspection: registry.Inspection{Exists: true}}, false, "BackendResourceExists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bky := &bucketyv1.Buckety{
				ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "t1", Finalizers: []string{bucketyv1.FinalizerCleanup}},
				Spec:       bucketyv1.BucketySpec{Backend: "be", Name: "shared.events"},
				Status: bucketyv1.BucketyStatus{Conditions: []metav1.Condition{
					{Type: "NameNotAllowed", Status: metav1.ConditionTrue, Reason: "OutsideAllowedPrefixes", LastTransitionTime: metav1.Now()},
				}},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, bky).
				WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).Build()
			r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
				"be": {Name: "be", Driver: tc.driver, AllowedNamePrefixes: []string{"site-${namespace}."}},
			}}}
			key := types.NamespacedName{Namespace: "t1", Name: "events"}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			var got bucketyv1.Buckety
			if err := cl.Get(ctx, key, &got); err != nil {
				t.Fatal(err)
			}
			if c := meta.FindStatusCondition(got.Status.Conditions, "NameNotAllowed"); c != nil {
				t.Errorf("stale NameNotAllowed kept: %+v", c)
			}
			if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || c.Reason != tc.wantReason {
				t.Errorf("Ready: %+v, want reason %s", c, tc.wantReason)
			}
			if got.Status.BackendResourceName != "" {
				t.Errorf("claimed %q", got.Status.BackendResourceName)
			}
		})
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
