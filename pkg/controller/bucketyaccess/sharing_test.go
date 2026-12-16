package bucketyaccess

import (
	"context"
	"slices"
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

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
)

func sharingScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func ns(name string, labels map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// readyTopic is a provisioned, Ready Buckety on backend be whose
// resource is <namespace>.<name>.
func readyTopic(namespace, name string, labels map[string]string, shared ...bucketyv1.SharedWith) *bucketyv1.Buckety {
	return &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec:       bucketyv1.BucketySpec{Backend: "be", SharedWith: shared},
		Status: bucketyv1.BucketyStatus{
			Backend: "be", BackendResourceName: namespace + "." + name,
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "EnsuredOnBackend", LastTransitionTime: metav1.Now()}},
		},
	}
}

func shareWith(labels map[string]string, roles ...bucketyv1.Role) bucketyv1.SharedWith {
	return bucketyv1.SharedWith{NamespaceSelector: metav1.LabelSelector{MatchLabels: labels}, Roles: roles}
}

func getAccess(t *testing.T, cl client.Client, namespace, name string) bucketyv1.BucketyAccess {
	t.Helper()
	var got bucketyv1.BucketyAccess
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func readyReason(a bucketyv1.BucketyAccess) string {
	if c := meta.FindStatusCondition(a.Status.Conditions, "Ready"); c != nil {
		return string(c.Status) + "/" + c.Reason
	}
	return ""
}

// An access in another namespace is granted while the Buckety's
// sharedWith admits it, revoked (Secret kept) when the entry goes,
// and granted again when it is back. The Buckety's name is checked
// against the prefixes of the Buckety's namespace, not the access's.
func TestCrossNamespaceAccess(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	bky := readyTopic("platform", "events", nil, shareWith(map[string]string{"tenant": "true"}, bucketyv1.RoleReader))
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "events-reader", Namespace: "site-a", UID: "uid-r", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "platform"},
			CredentialsSecretName: "events-reader", Role: bucketyv1.RoleReader,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns("platform", nil), ns("site-a", map[string]string{"tenant": "true"}), bky, access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "User:site-a.events-reader", minted: true, data: map[string][]byte{"topic": []byte("platform.events")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: restoringRecorder{rec}, AllowedNamePrefixes: []string{"${namespace}."}},
	}}}

	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	got := getAccess(t, cl, "site-a", "events-reader")
	if rec.req == nil || rec.req.BucketyName != "platform.events" || rec.req.AccessNamespace != "site-a" || rec.req.BySelector {
		t.Fatalf("grant request %+v, status %+v", rec.req, got.Status)
	}
	if readyReason(got) != "True/SecretMinted" || got.Status.Principal != "User:site-a.events-reader" {
		t.Errorf("status %+v", got.Status)
	}
	var secret corev1.Secret
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "site-a", Name: "events-reader"}, &secret); err != nil {
		t.Fatalf("Secret in the access's namespace: %v", err)
	}

	// The entry is withdrawn: revoked, Secret kept for the driver to
	// restore the principal from.
	bky.Spec.SharedWith = nil
	if err := cl.Update(ctx, bky); err != nil {
		t.Fatal(err)
	}
	rec.req = nil
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	got = getAccess(t, cl, "site-a", "events-reader")
	if !slices.Equal(rec.revoked, []string{"User:site-a.events-reader"}) || rec.req != nil {
		t.Errorf("revoked %v, granted %+v", rec.revoked, rec.req)
	}
	if readyReason(got) != "False/NotShared" || got.Status.Principal != "" {
		t.Errorf("status %+v", got.Status)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || !strings.Contains(c.Message, `does not share with namespace "site-a" as Reader`) {
		t.Errorf("message: %+v", c)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "site-a", Name: "events-reader"}, &secret); err != nil {
		t.Errorf("Secret deleted on revocation: %v", err)
	}

	// A cache that lags the entry's return: the API server admits,
	// so nothing is revoked and the grant resumes.
	r.Live = liveBuckety{Client: cl, bky: readyTopic("platform", "events", nil, shareWith(map[string]string{"tenant": "true"}, bucketyv1.RoleReader))}
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	got = getAccess(t, cl, "site-a", "events-reader")
	if len(rec.revoked) != 1 || rec.req == nil || readyReason(got) != "True/SecretMinted" {
		t.Fatalf("after a live admission: revoked %v, granted %v, status %+v", rec.revoked, rec.req != nil, got.Status)
	}
	if string(rec.req.ExistingSecretData["topic"]) != "platform.events" {
		t.Errorf("the kept Secret was not handed to the driver to restore: %v", rec.req.ExistingSecretData)
	}

	// The namespace loses its label (cache and API server agree).
	r.Live = nil
	bky.Spec.SharedWith = []bucketyv1.SharedWith{shareWith(map[string]string{"tenant": "true"}, bucketyv1.RoleReader)}
	if err := cl.Update(ctx, bky); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(ctx, ns("site-a", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	if got = getAccess(t, cl, "site-a", "events-reader"); readyReason(got) != "False/NotShared" || len(rec.revoked) != 2 {
		t.Errorf("after the label went: revoked %v, status %+v", rec.revoked, got.Status)
	}
}

// restoringRecorder recreates a revoked principal from the Secret,
// like kadm and mysql.
type restoringRecorder struct{ *grantRecorder }

func (restoringRecorder) RestoresFromSecret() bool { return true }

// A revoked credential that the driver cannot recreate (a gcs
// service account key) is dead: its Secret goes with the revocation,
// so that re-admission mints a new credential instead of handing the
// dead one back to the driver as ExistingSecretData.
func TestRevokedCredentialReMinted(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	bky := readyTopic("platform", "events", nil, shareWith(map[string]string{"tenant": "true"}, bucketyv1.RoleReader))
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "events-reader", Namespace: "site-a", UID: "uid-r", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef:            bucketyv1.BucketyRef{Name: "events", Namespace: "platform"},
			CredentialsSecretName: "events-reader", Role: bucketyv1.RoleReader,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns("platform", nil), ns("site-a", map[string]string{"tenant": "true"}), bky, access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "projects/p/serviceAccounts/sa/keys/k1", minted: true, data: map[string][]byte{"serviceAccountKey": []byte("k1")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: rec},
	}}}
	secretKey := types.NamespacedName{Namespace: "site-a", Name: "events-reader"}
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	var secret corev1.Secret
	if err := cl.Get(ctx, secretKey, &secret); err != nil {
		t.Fatalf("Secret not written: %v", err)
	}

	bky.Spec.SharedWith = nil
	if err := cl.Update(ctx, bky); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	got := getAccess(t, cl, "site-a", "events-reader")
	if !slices.Equal(rec.revoked, []string{"projects/p/serviceAccounts/sa/keys/k1"}) || readyReason(got) != "False/NotShared" || got.Status.Principal != "" {
		t.Fatalf("revoked %v, status %+v", rec.revoked, got.Status)
	}
	if err := cl.Get(ctx, secretKey, &secret); !apierrors.IsNotFound(err) {
		t.Errorf("Secret with the revoked credential kept: %v", err)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || !strings.Contains(c.Message, "a new one is minted if access resumes") {
		t.Errorf("message: %+v", c)
	}

	// Admitted again: the driver is asked for a new credential.
	bky.Spec.SharedWith = []bucketyv1.SharedWith{shareWith(map[string]string{"tenant": "true"}, bucketyv1.RoleReader)}
	if err := cl.Update(ctx, bky); err != nil {
		t.Fatal(err)
	}
	rec.req = nil
	rec.principal = "projects/p/serviceAccounts/sa/keys/k2"
	rec.data = map[string][]byte{"serviceAccountKey": []byte("k2")}
	if _, err := r.Reconcile(ctx, reconcilerRequest("site-a", "events-reader")); err != nil {
		t.Fatal(err)
	}
	if rec.req == nil || rec.req.ExistingSecretData != nil {
		t.Fatalf("re-admission handed the driver %v, want no existing data", rec.req)
	}
	got = getAccess(t, cl, "site-a", "events-reader")
	if readyReason(got) != "True/SecretMinted" || got.Status.Principal != "projects/p/serviceAccounts/sa/keys/k2" {
		t.Errorf("status %+v", got.Status)
	}
	if err := cl.Get(ctx, secretKey, &secret); err != nil || string(secret.Data["serviceAccountKey"]) != "k2" {
		t.Errorf("Secret after re-admission: %v %v", err, secret.Data)
	}
	if len(rec.revoked) != 1 {
		t.Errorf("revoked again: %v", rec.revoked)
	}
}

// liveBuckety is an API server view with a newer Buckety than the
// cache, and otherwise the same objects.
type liveBuckety struct {
	client.Client
	bky *bucketyv1.Buckety
}

func (l liveBuckety) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if b, ok := obj.(*bucketyv1.Buckety); ok && key == client.ObjectKeyFromObject(l.bky) {
		l.bky.DeepCopyInto(b)
		return nil
	}
	return l.Client.Get(ctx, key, obj, opts...)
}

// selectingRecorder is a grantRecorder for a driver that grants one
// principal many resources.
type selectingRecorder struct{ *grantRecorder }

func (selectingRecorder) SupportsSelector() bool { return true }

// An access with bucketySelector is granted every matching Buckety
// that admits it, on its backend; status lists what is granted and
// what is excluded and why; changes to labels and sharedWith move
// the grant; deletion revokes the one principal.
func TestSelectorAccess(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	grant := map[string]string{"example.com/grant": "user-states"}
	idpWriter := shareWith(map[string]string{corev1.LabelMetadataName: "idp"}, bucketyv1.RoleWriter)

	otherBackend := readyTopic("site-d", "user-states", grant, idpWriter)
	otherBackend.Spec.Backend, otherBackend.Status.Backend = "other", "other"
	notReady := readyTopic("site-e", "user-states", grant, idpWriter)
	notReady.Status.Conditions[0].Status = metav1.ConditionFalse
	notProvisioned := readyTopic("site-h", "user-states", grant, idpWriter)
	notProvisioned.Status = bucketyv1.BucketyStatus{}
	// Two Bucketies on one topic: one ACL set.
	sameTopic := readyTopic("site-g", "user-states", grant, idpWriter)
	sameTopic.Status.BackendResourceName = "site-a.user-states"
	objs := []client.Object{
		ns("idp", nil),
		readyTopic("site-a", "user-states", grant, idpWriter),
		readyTopic("site-b", "user-states", grant, idpWriter),
		readyTopic("site-c", "user-states", grant),
		otherBackend,
		notReady,
		readyTopic("site-f", "user-states", grant, shareWith(map[string]string{corev1.LabelMetadataName: "idp"}, bucketyv1.RoleReader)),
		sameTopic,
		notProvisioned,
		readyTopic("site-a", "unlabelled", nil, idpWriter),
		readyTopic("idp", "own", grant),
	}
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "user-states", Namespace: "idp", UID: "uid-s", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: &metav1.LabelSelector{MatchLabels: grant}, Backend: "be",
			CredentialsSecretName: "user-states", Role: bucketyv1.RoleWriter,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append(objs, access)...).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "User:idp.user-states", minted: true, data: map[string][]byte{"username": []byte("idp.user-states")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: selectingRecorder{rec}, AllowedNamePrefixes: []string{"${namespace}."}},
	}}}
	// site-g may use site-a's topic name.
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "site-g", Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "site-a."}}}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"site-a", "site-b", "site-c", "site-d", "site-e", "site-f", "site-h"} {
		if err := cl.Create(ctx, ns(n, nil)); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func() bucketyv1.BucketyAccess {
		t.Helper()
		rec.req = nil
		if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
			t.Fatal(err)
		}
		return getAccess(t, cl, "idp", "user-states")
	}

	got := reconcile()
	if rec.req == nil || !rec.req.BySelector || rec.req.BucketyName != "" {
		t.Fatalf("grant request %+v, status %+v", rec.req, got.Status)
	}
	if want := []string{"idp.own", "site-a.user-states", "site-b.user-states"}; !slices.Equal(rec.req.BucketyNames, want) {
		t.Errorf("BucketyNames %v, want %v", rec.req.BucketyNames, want)
	}
	wantGrants := []bucketyv1.Grant{
		{Namespace: "idp", Name: "own", Resource: "idp.own"},
		{Namespace: "site-a", Name: "user-states", Resource: "site-a.user-states"},
		{Namespace: "site-b", Name: "user-states", Resource: "site-b.user-states"},
		{Namespace: "site-g", Name: "user-states", Resource: "site-a.user-states"},
	}
	if !slices.Equal(got.Status.Grants, wantGrants) {
		t.Errorf("grants %+v", got.Status.Grants)
	}
	wantExcluded := []bucketyv1.Exclusion{
		{Namespace: "site-c", Name: "user-states", Reason: "NotShared"},
		{Namespace: "site-d", Name: "user-states", Reason: "OtherBackend"},
		{Namespace: "site-e", Name: "user-states", Reason: "NotReady"},
		{Namespace: "site-f", Name: "user-states", Reason: "NotShared"},
		{Namespace: "site-h", Name: "user-states", Reason: "NotProvisioned"},
	}
	if !slices.Equal(got.Status.Excluded, wantExcluded) {
		t.Errorf("excluded %+v", got.Status.Excluded)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Excluded"); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Several" || !strings.Contains(c.Message, "site-c/user-states: NotShared") {
		t.Errorf("Excluded condition %+v", c)
	}
	if readyReason(got) != "True/SecretMinted" || got.Status.Principal != "User:idp.user-states" {
		t.Errorf("status %+v", got.Status)
	}

	// site-b loses its label: the Buckety watch finds the access by
	// its grant, and the next pass withdraws it. site-a turns
	// Ready=False for a moment and keeps its grant. site-g's
	// namespace loses the annotation that allowed its name.
	update := func(namespace, name string, f func(*bucketyv1.Buckety)) {
		t.Helper()
		var b bucketyv1.Buckety
		if err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &b); err != nil {
			t.Fatal(err)
		}
		f(&b)
		if err := cl.Update(ctx, &b); err != nil {
			t.Fatal(err)
		}
		if err := cl.Status().Update(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	update("site-b", "user-states", func(b *bucketyv1.Buckety) { b.Labels = nil })
	var siteB bucketyv1.Buckety
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "site-b", Name: "user-states"}, &siteB); err != nil {
		t.Fatal(err)
	}
	if reqs := r.bucketyToAccesses(ctx, &siteB); len(reqs) != 1 || reqs[0].Name != "user-states" || reqs[0].Namespace != "idp" {
		t.Errorf("Buckety watch for an unlabelled, granted Buckety: %v", reqs)
	}
	update("site-a", "user-states", func(b *bucketyv1.Buckety) { b.Status.Conditions[0].Status = metav1.ConditionFalse })
	if err := cl.Update(ctx, ns("site-g", nil)); err != nil {
		t.Fatal(err)
	}
	got = reconcile()
	if want := []string{"idp.own", "site-a.user-states"}; rec.req == nil || !slices.Equal(rec.req.BucketyNames, want) {
		t.Errorf("after the changes: BucketyNames %v, want %v", rec.req, want)
	}
	if len(got.Status.Grants) != 2 || got.Status.Grants[1].Namespace != "site-a" {
		t.Errorf("grants %+v", got.Status.Grants)
	}
	if !slices.Contains(got.Status.Excluded, bucketyv1.Exclusion{Namespace: "site-g", Name: "user-states", Reason: "NameNotAllowed"}) {
		t.Errorf("excluded %+v", got.Status.Excluded)
	}
	if reqs := r.bucketyToAccesses(ctx, &siteB); len(reqs) != 0 {
		t.Errorf("Buckety watch for a withdrawn Buckety: %v", reqs)
	}

	// Nothing matches any more: the credential and Secret stay, with
	// no topics, so the client can keep running until one does.
	for _, b := range []string{"site-a", "site-c", "site-d", "site-e", "site-f", "site-g", "site-h"} {
		update(b, "user-states", func(b *bucketyv1.Buckety) { b.Labels = nil })
	}
	update("idp", "own", func(b *bucketyv1.Buckety) { b.Labels = nil })
	got = reconcile()
	if rec.req == nil || len(rec.req.BucketyNames) != 0 || len(got.Status.Grants) != 0 || readyReason(got) != "True/SecretMinted" {
		t.Errorf("with no match: request %+v, status %+v", rec.req, got.Status)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Excluded"); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Excluded condition with no match: %+v", c)
	}

	// Deletion revokes the principal and releases the finalizer.
	if err := cl.Delete(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.revoked, []string{"User:idp.user-states"}) {
		t.Errorf("revoked %v", rec.revoked)
	}
	var gone bucketyv1.BucketyAccess
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "idp", Name: "user-states"}, &gone); err == nil {
		t.Errorf("access still there: %+v", gone.ObjectMeta)
	}
}

// A backend whose driver grants a principal only one resource
// refuses an access with bucketySelector, on status, without a
// grant.
func TestSelectorAccessUnsupportedDriver(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "all", Namespace: "idp", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}, Backend: "be",
			CredentialsSecretName: "all",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns("idp", nil), access).
		WithStatusSubresource(&bucketyv1.BucketyAccess{}).Build()
	rec := &grantRecorder{}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: rec},
	}}}
	if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "all")); err != nil {
		t.Fatal(err)
	}
	got := getAccess(t, cl, "idp", "all")
	if rec.req != nil || readyReason(got) != "False/InvalidSpec" {
		t.Errorf("granted %v, status %+v", rec.req != nil, got.Status)
	}
}

// A Namespace annotation that allows a Buckety's name, applied
// together with the Buckety: the cache may not have it yet, and an
// exclusion as NameNotAllowed is confirmed live, as for a bucketyRef
// access, since nothing re-enqueues the access when the cache
// catches up (an annotation is not a label change).
func TestSelectorNameCheckConfirmedLive(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	grant := map[string]string{"example.com/grant": "user-states"}
	borrowed := readyTopic("site-g", "user-states", grant, shareWith(map[string]string{corev1.LabelMetadataName: "idp"}, bucketyv1.RoleWriter))
	borrowed.Status.BackendResourceName = "site-a.user-states"
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "user-states", Namespace: "idp", UID: "uid-s", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: &metav1.LabelSelector{MatchLabels: grant}, Backend: "be",
			CredentialsSecretName: "user-states", Role: bucketyv1.RoleWriter,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns("idp", nil), ns("site-g", nil), borrowed, access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "User:idp.user-states", minted: true, data: map[string][]byte{"username": []byte("idp.user-states")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: selectingRecorder{rec}, AllowedNamePrefixes: []string{"${namespace}."}},
	}}}
	r.Live = liveNamespace{Client: cl, ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "site-g", Annotations: map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: "site-a."},
	}}}
	if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
		t.Fatal(err)
	}
	got := getAccess(t, cl, "idp", "user-states")
	if len(got.Status.Excluded) != 0 || len(got.Status.Grants) != 1 || got.Status.Grants[0].Resource != "site-a.user-states" {
		t.Errorf("with the annotation live only: grants %+v, excluded %+v", got.Status.Grants, got.Status.Excluded)
	}

	// The API server agrees with the cache: excluded.
	r.Live = cl
	if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
		t.Fatal(err)
	}
	got = getAccess(t, cl, "idp", "user-states")
	if !slices.Equal(got.Status.Excluded, []bucketyv1.Exclusion{{Namespace: "site-g", Name: "user-states", Reason: "NameNotAllowed"}}) {
		t.Errorf("without the annotation: excluded %+v", got.Status.Excluded)
	}
}

// A Buckety being deleted is withdrawn from a selector access; when
// an excluded Buckety stops matching, the Buckety watch finds the
// access by its exclusion, so status.excluded does not go stale.
func TestSelectorExclusionDeletingAndWatched(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	grant := map[string]string{"example.com/grant": "user-states"}
	idpWriter := shareWith(map[string]string{corev1.LabelMetadataName: "idp"}, bucketyv1.RoleWriter)
	going := readyTopic("site-a", "user-states", grant, idpWriter)
	going.Finalizers = []string{bucketyv1.FinalizerCleanup}
	access := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "user-states", Namespace: "idp", UID: "uid-s", Finalizers: []string{bucketyv1.FinalizerCleanup}},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketySelector: &metav1.LabelSelector{MatchLabels: grant}, Backend: "be",
			CredentialsSecretName: "user-states", Role: bucketyv1.RoleWriter,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns("idp", nil), ns("site-a", nil), ns("site-b", nil), going,
			readyTopic("site-b", "user-states", grant), access).
		WithStatusSubresource(&bucketyv1.Buckety{}, &bucketyv1.BucketyAccess{}).
		Build()
	rec := &grantRecorder{principal: "User:idp.user-states", minted: true, data: map[string][]byte{"username": []byte("idp.user-states")}}
	r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{
		"be": {Name: "be", Driver: selectingRecorder{rec}},
	}}}
	reconcile := func() bucketyv1.BucketyAccess {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
			t.Fatal(err)
		}
		return getAccess(t, cl, "idp", "user-states")
	}
	if got := reconcile(); len(got.Status.Grants) != 1 || got.Status.Grants[0].Namespace != "site-a" {
		t.Fatalf("grants %+v, excluded %+v", got.Status.Grants, got.Status.Excluded)
	}

	if err := cl.Delete(ctx, going); err != nil {
		t.Fatal(err)
	}
	got := reconcile()
	want := []bucketyv1.Exclusion{
		{Namespace: "site-a", Name: "user-states", Reason: "Deleting"},
		{Namespace: "site-b", Name: "user-states", Reason: "NotShared"},
	}
	if len(got.Status.Grants) != 0 || !slices.Equal(got.Status.Excluded, want) {
		t.Errorf("grants %+v, excluded %+v", got.Status.Grants, got.Status.Excluded)
	}
	if rec.req == nil || len(rec.req.BucketyNames) != 0 {
		t.Errorf("grant request with a Buckety being deleted: %+v", rec.req)
	}

	var siteB bucketyv1.Buckety
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "site-b", Name: "user-states"}, &siteB); err != nil {
		t.Fatal(err)
	}
	siteB.Labels = nil
	if reqs := r.bucketyToAccesses(ctx, &siteB); len(reqs) != 1 || reqs[0].Namespace != "idp" || reqs[0].Name != "user-states" {
		t.Errorf("Buckety watch for an excluded Buckety that no longer matches: %v", reqs)
	}
	other := siteB.DeepCopy()
	other.Name = "unrelated"
	if reqs := r.bucketyToAccesses(ctx, other); len(reqs) != 0 {
		t.Errorf("Buckety watch for an unrelated Buckety: %v", reqs)
	}
}

// A Namespace's label change concerns the accesses in it that
// sharedWith decides on, not those that name a Buckety in their own
// namespace.
func TestNamespaceToAccesses(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	mk := func(namespace, name string, f func(*bucketyv1.BucketyAccessSpec)) *bucketyv1.BucketyAccess {
		a := &bucketyv1.BucketyAccess{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       bucketyv1.BucketyAccessSpec{CredentialsSecretName: name},
		}
		f(&a.Spec)
		return a
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		mk("site-a", "cross", func(s *bucketyv1.BucketyAccessSpec) {
			s.BucketyRef = bucketyv1.BucketyRef{Name: "events", Namespace: "platform"}
		}),
		mk("site-a", "selector", func(s *bucketyv1.BucketyAccessSpec) {
			s.BucketySelector, s.Backend = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}, "be"
		}),
		mk("site-a", "own", func(s *bucketyv1.BucketyAccessSpec) { s.BucketyRef = bucketyv1.BucketyRef{Name: "events"} }),
		mk("site-a", "own-explicit", func(s *bucketyv1.BucketyAccessSpec) {
			s.BucketyRef = bucketyv1.BucketyRef{Name: "events", Namespace: "site-a"}
		}),
		mk("site-b", "cross", func(s *bucketyv1.BucketyAccessSpec) {
			s.BucketyRef = bucketyv1.BucketyRef{Name: "events", Namespace: "platform"}
		}),
	).Build()
	r := &Reconciler{Client: cl, Scheme: scheme}
	var got []string
	for _, req := range r.namespaceToAccesses(ctx, ns("site-a", nil)) {
		got = append(got, req.String())
	}
	slices.Sort(got)
	if want := []string{"site-a/cross", "site-a/selector"}; !slices.Equal(got, want) {
		t.Errorf("namespaceToAccesses %v, want %v", got, want)
	}
}

// Deleting a selector access whose backend is gone from the config
// waits while its principal is a credential to revoke, and lets go
// when there is none.
func TestSelectorDeletionBackendMissing(t *testing.T) {
	ctx := context.Background()
	scheme := sharingScheme(t)
	for _, revocable := range []bool{true, false} {
		access := &bucketyv1.BucketyAccess{
			ObjectMeta: metav1.ObjectMeta{Name: "user-states", Namespace: "idp", UID: "uid-s", Finalizers: []string{bucketyv1.FinalizerCleanup}},
			Spec: bucketyv1.BucketyAccessSpec{
				BucketySelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}, Backend: "gone",
				CredentialsSecretName: "user-states", Role: bucketyv1.RoleWriter,
			},
			Status: bucketyv1.BucketyAccessStatus{Principal: "User:idp.user-states", PrincipalRevocable: revocable},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns("idp", nil), access).
			WithStatusSubresource(&bucketyv1.BucketyAccess{}).Build()
		r := &Reconciler{Client: cl, Scheme: scheme, Config: &config.Loaded{Backends: map[string]config.Backend{}}}
		if err := cl.Delete(ctx, access); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, reconcilerRequest("idp", "user-states")); err != nil {
			t.Fatal(err)
		}
		var got bucketyv1.BucketyAccess
		err := cl.Get(ctx, types.NamespacedName{Namespace: "idp", Name: "user-states"}, &got)
		switch {
		case revocable && err != nil:
			t.Errorf("revocable principal, backend gone: released (%v)", err)
		case revocable:
			c := meta.FindStatusCondition(got.Status.Conditions, "Ready")
			if c == nil || c.Reason != "BackendUnavailable" || !strings.Contains(c.Message, `backend "gone"`) {
				t.Errorf("revocable principal, backend gone: Ready %+v", c)
			}
		case !apierrors.IsNotFound(err):
			t.Errorf("no revocable principal, backend gone: not released (%v, finalizers %v)", err, got.Finalizers)
		}
	}
}
