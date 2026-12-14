package bucketyaccess

import (
	"context"
	"errors"
	"strings"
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
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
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

// The Namespace is not in the cache (applied together with the
// Buckety): the reconciler asks the API server, and grants or revokes
// on its answer. A Namespace absent from both is an error that
// neither grants nor revokes.
func TestAccessNamespaceAbsentFromCache(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	liveWith := func(annotations map[string]string) client.Reader {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: "new-ns", Annotations: annotations,
		}}).Build()
	}
	for _, tc := range []struct {
		name        string
		live        client.Reader
		wantErr     bool
		wantGranted bool
		wantRevoked bool
	}{
		{"allowed by the live Namespace", liveWith(map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "shared-events."}), false, true, false},
		{"denied by the live Namespace", liveWith(nil), false, false, true},
		{"absent from the API server too", fake.NewClientBuilder().WithScheme(scheme).Build(), true, false, false},
		{"no live reader", nil, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := metav1.Now()
			bky := &bucketyv1.Buckety{
				ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "new-ns"},
				Spec:       bucketyv1.BucketySpec{Backend: "be"},
				Status: bucketyv1.BucketyStatus{
					Backend: "be", BackendResourceName: "shared-events.001",
					Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "EnsuredOnBackend", LastTransitionTime: now}},
				},
			}
			access := &bucketyv1.BucketyAccess{
				ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "new-ns", Finalizers: []string{bucketyv1.FinalizerCleanup}},
				Spec:       bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events"}, CredentialsSecretName: "reader-creds"},
				Status:     bucketyv1.BucketyAccessStatus{Principal: "User:new-ns.reader", PrincipalRevocable: true},
			}
			// No Namespace object in the cache.
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bky, access).
				WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).Build()
			rec := &grantRecorder{principal: "User:new-ns.reader", data: map[string][]byte{"topic": []byte("shared-events.001")}}
			r := &Reconciler{Client: cl, Scheme: scheme, Live: tc.live, Config: &config.Loaded{Backends: map[string]config.Backend{
				"be": {Name: "be", Driver: rec, AllowedNamePrefixes: []string{"site-${namespace}."}},
			}}}
			_, err := r.Reconcile(ctx, reconcilerRequest("new-ns", "reader"))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if granted := rec.req != nil; granted != tc.wantGranted {
				t.Errorf("granted = %v, want %v", granted, tc.wantGranted)
			}
			if revoked := len(rec.revoked) > 0; revoked != tc.wantRevoked {
				t.Errorf("revoked = %v, want %v", rec.revoked, tc.wantRevoked)
			}
		})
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

// accessValidator is a grantRecorder whose driver validates the
// whole access (registry.ValidateAccess), not only its parameters.
type accessValidator struct {
	*grantRecorder
	seen *registry.AccessRequest
}

func (a accessValidator) ValidateAccess(req registry.AccessRequest) error {
	*a.seen = req
	if req.Role == string(bucketyv1.RoleReader) && req.Parameters["group"] != req.Namespace+".g" {
		return errors.New("parameters.group must be <namespace>.g for Reader")
	}
	return nil
}

// The reconciler validates an access through the driver's
// ValidateAccess, with its namespace, name and role, before every
// grant: the check admission cannot make before the Buckety exists,
// or makes not at all without the webhook.
func TestAccessValidatedByItsDriverBeforeGrant(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := metav1.Now()
	bky := &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: "t1"},
		Spec:       bucketyv1.BucketySpec{Backend: "be"},
		Status: bucketyv1.BucketyStatus{
			Backend: "be", BackendResourceName: "t1.events",
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "EnsuredOnBackend", LastTransitionTime: now}},
		},
	}
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "t1", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef: bucketyv1.BucketyRef{Name: "events"}, CredentialsSecretName: "reader-creds",
			Role: bucketyv1.RoleReader, Parameters: map[string]string{"group": "t2.g"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(bky, access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{data: map[string][]byte{"topic": []byte("t1.events")}}
	seen := &registry.AccessRequest{}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: accessValidator{grantRecorder: rec, seen: seen}},
	}}}
	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	var got bucketyv1.BucketyAccess
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "t1", Name: "reader"}, &got); err != nil {
		t.Fatal(err)
	}
	if seen.Namespace != "t1" || seen.Name != "reader" || seen.Role != "Reader" || seen.Parameters["group"] != "t2.g" {
		t.Errorf("ValidateAccess got %+v", *seen)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || c.Reason != "InvalidParameters" || !strings.Contains(c.Message, "<namespace>.g") {
		t.Errorf("conditions: %+v", got.Status.Conditions)
	}
	if rec.req != nil {
		t.Error("granted an access its driver rejects")
	}

	got.Spec.Parameters = map[string]string{"group": "t1.g"}
	if err := cl.Update(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcilerRequest("t1", "reader")); err != nil {
		t.Fatal(err)
	}
	if rec.req == nil {
		t.Error("a valid access was not granted")
	}
}
