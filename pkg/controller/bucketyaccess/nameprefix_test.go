package bucketyaccess

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
)

// When the annotation that allowed a Buckety's name is withdrawn,
// its accesses' principals are revoked and forgotten, the Secret is
// kept, and the grant resumes once the name is allowed again.
func TestAccessRevokedWhenNameNotAllowed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := metav1.Now()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "t1"}}
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "t1"},
		Spec:       bucketyv1.BucketySpec{Backend: "be"},
		Status: bucketyv1.BucketyStatus{
			Backend: "be", BackendResourceName: "shared-events.001",
			// The Buckety reconciler may not have caught up yet: Ready
			// must not let the grant through.
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "EnsuredOnBackend", LastTransitionTime: now}},
		},
	}
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "t1", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec:       bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events"}, CredentialsSecretName: "reader-creds"},
		Status:     bucketyv1.BucketyAccessStatus{Principal: "User:t1.reader", PrincipalRevocable: true},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns, bky, access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "User:t1.reader", data: map[string][]byte{"topic": []byte("shared-events.001")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: rec, AllowedNamePrefixes: []string{"site-${namespace}."}},
	}}}
	get := func() bucketyv1.BucketyAccess {
		t.Helper()
		var got bucketyv1.BucketyAccess
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "t1", Name: "reader"}, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	got := get()
	if len(rec.revoked) != 1 || rec.revoked[0] != "User:t1.reader" {
		t.Errorf("revoked %v", rec.revoked)
	}
	if rec.req != nil {
		t.Error("granted despite the name being outside the prefixes")
	}
	if got.Status.Principal != "" || got.Status.PrincipalRevocable {
		t.Errorf("principal kept: %+v", got.Status)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || c.Reason != "NameNotAllowed" {
		t.Errorf("conditions: %+v", got.Status.Conditions)
	}

	// Again: nothing more to revoke.
	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	if len(rec.revoked) != 1 {
		t.Errorf("revoked again: %v", rec.revoked)
	}

	// Annotated: granted again.
	ns.Annotations = map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared-events."}
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	got = get()
	if rec.req == nil || got.Status.Principal != "User:t1.reader" || !meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") {
		t.Errorf("not granted again: %+v", got.Status)
	}

	// The cache loses the annotation but the API server has it (a
	// lagging cache): no revocation.
	ns.Annotations = nil
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	r.Live = liveNamespace{Client: cl, ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "t1",
		Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared-events."},
	}}}
	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	if got = get(); len(rec.revoked) != 1 || got.Status.Principal != "User:t1.reader" {
		t.Errorf("revoked on a stale cache: %v %+v", rec.revoked, got.Status)
	}
}

// liveNamespace is an API server view that has a newer Namespace
// than the cache, and otherwise the same objects.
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
