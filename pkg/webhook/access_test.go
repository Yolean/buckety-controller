package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// scopedValidator validates against a kadm backend with per-access
// credentials and allowedNamePrefixes, reading objs.
func scopedValidator(t *testing.T, objs ...client.Object) *Validator {
	t.Helper()
	f, _ := registry.Lookup("kadm")
	d, err := f(json.RawMessage(`{"seedBrokers":["127.0.0.1:1"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"u","password":"p"},"securityProtocol":"SASL_PLAINTEXT"}`))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bucketyv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &Validator{
		Config: &config.Loaded{Backends: map[string]config.Backend{
			"stream": {Name: "stream", Driver: d, AllowedNamePrefixes: []string{"site-${namespace}."}},
		}},
		Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
	}
}

func review(t *testing.T, v *Validator, kind string, op admissionv1.Operation, obj, old any) admission.Response {
	t.Helper()
	raw := func(o any) runtime.RawExtension {
		if o == nil {
			return runtime.RawExtension{}
		}
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: b}
	}
	return v.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Kind: metav1.GroupVersionKind{Kind: kind}, Operation: op, Object: raw(obj), OldObject: raw(old),
	}})
}

func namespace(name string, prefixes string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if prefixes != "" {
		ns.Annotations = map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: prefixes}
	}
	return ns
}

func topic(ns, name, specName string) *bucketyv1.Buckety {
	return &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       bucketyv1.BucketySpec{Backend: "stream", Name: specName},
	}
}

func access(ns, name, bky string, role bucketyv1.Role, params map[string]string) *bucketyv1.BucketyAccess {
	return &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef: bucketyv1.BucketyRef{Name: bky}, CredentialsSecretName: name, Role: role, Parameters: params,
		},
	}
}

func wantDenied(t *testing.T, res admission.Response, substr string) {
	t.Helper()
	if res.Allowed {
		t.Fatalf("allowed, want denied with %q", substr)
	}
	if !strings.Contains(res.Result.Message, substr) {
		t.Fatalf("denied with %q, want %q", res.Result.Message, substr)
	}
}

func wantAllowed(t *testing.T, res admission.Response) {
	t.Helper()
	if !res.Allowed {
		t.Fatalf("denied: %s", res.Result.Message)
	}
}

func TestBucketyNamePrefixes(t *testing.T) {
	v := scopedValidator(t, namespace("site-a", ""), namespace("keycloak-v3", "keycloak-v3-events."))
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "ops", "site-${namespace}.operations.001"), nil))
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "ops", "site-b.operations.001"), nil),
		`"site-b.operations.001" does not start with a prefix namespace "site-a" may use`)
	// The default spec.name, metadata.name, is outside the prefix.
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "ops", ""), nil), "does not start")
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, topic("keycloak-v3", "events", "keycloak-v3-events.001"), nil))
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, topic("missing", "x", "site-missing.x"), nil), "")

	// A stamped Buckety is not re-checked at admission (the
	// reconciler does), and one being deleted is never checked.
	stamped := topic("site-a", "ops", "elsewhere.001")
	stamped.Status.BackendResourceName = "elsewhere.001"
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Update, stamped, stamped))
	deleting := topic("site-a", "ops", "elsewhere.001")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{bucketyv1.FinalizerCleanup}
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Update, deleting, deleting))
}

func TestAccessValidatedByItsDriver(t *testing.T) {
	bky := topic("site-a", "ops", "site-a.operations.001")
	v := scopedValidator(t, bky)

	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "site-a.reader"}), nil))
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReader, nil), nil), "consumerGroupPrefix is required")
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReadWrite, map[string]string{"consumerGroupPrefix": "site-b.reader"}), nil), "must start with the access's namespace")
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "writer", "ops", bucketyv1.RoleWriter, nil), nil))
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "writer", "ops", bucketyv1.RoleWriter, map[string]string{"consumerGroupPrefix": "site-a.writer"}), nil))
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "writer", "ops", bucketyv1.RoleWriter, map[string]string{"consumerGroupPrefix": "site-b.writer"}), nil), "must start with the access's namespace")
	// The Buckety may not exist yet: the reconciler validates then.
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "later", bucketyv1.RoleReader, nil), nil))

	// An update that leaves role and parameters alone passes, so an
	// access made invalid by a backend change can still lose its
	// finalizer; a change of role is validated.
	invalid := access("site-a", "reader", "ops", bucketyv1.RoleReader, nil)
	labelled := invalid.DeepCopy()
	labelled.Labels = map[string]string{"x": "y"}
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Update, labelled, invalid))
	toRW := invalid.DeepCopy()
	toRW.Spec.Role = bucketyv1.RoleReadWrite
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Update, toRW, invalid), "required for role ReadWrite")

	// The controller's write of a defaultAccess admitted under
	// earlier rules: left to the reconciler.
	implicit := access("site-a", "ops-default", "ops", bucketyv1.RoleReadWrite, nil)
	implicit.Labels = map[string]string{bucketyv1.LabelImplicit: "true"}
	implicit.OwnerReferences = []metav1.OwnerReference{ownedBy("ops")}
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create, implicit, nil))
	// The label alone is anyone's to set: without the controller
	// reference to its Buckety the access is validated.
	labelOnly := implicit.DeepCopy()
	labelOnly.OwnerReferences = nil
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, labelOnly, nil), "consumerGroupPrefix is required")
	otherOwner := implicit.DeepCopy()
	otherOwner.OwnerReferences = []metav1.OwnerReference{ownedBy("other")}
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create, otherOwner, nil), "consumerGroupPrefix is required")
}

// ownedBy is the controller reference the Buckety controller sets on
// an implicit access.
func ownedBy(bky string) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: bucketyv1.GroupVersion.String(), Kind: "Buckety", Name: bky, UID: "u1",
		Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
	}
}

func TestDefaultAccessValidated(t *testing.T) {
	v := scopedValidator(t, namespace("site-a", ""))
	b := topic("site-a", "ops", "site-${namespace}.operations.001")
	b.Spec.DefaultAccess = &bucketyv1.DefaultAccess{CredentialsSecretName: "ops-topic"}
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, b, nil), "spec.defaultAccess: parameters.consumerGroupPrefix is required for role ReadWrite")
	b.Spec.DefaultAccess.Role = bucketyv1.RoleWriter
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, b, nil))

	// Unchanged on update: not re-validated.
	stamped := b.DeepCopy()
	stamped.Status.BackendResourceName = "site-a.operations.001"
	stamped.Spec.DefaultAccess.Role = bucketyv1.RoleReadWrite
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Update, stamped, stamped))
}

// kadm without securityProtocol keeps the v0.1 rules: no prefix
// needed, and a backend without allowedNamePrefixes takes any name.
func TestUnscopedBackendUnchanged(t *testing.T) {
	v := kadmValidator(t)
	v.Reader = scopedValidator(t, topic("t1", "ops", "")).Reader
	b := topic("t1", "ops", "")
	b.Spec.Backend = "stream"
	b.Spec.DefaultAccess = &bucketyv1.DefaultAccess{CredentialsSecretName: "ops-topic", Role: bucketyv1.RoleReader}
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, b, nil))
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create, access("t1", "r", "ops", bucketyv1.RoleReader, nil), nil))
}

// Objects applied together: the cache may not have a Namespace, its
// newest annotation, or a Buckety yet. The webhook then asks the API
// server (Validator.Live) instead of erroring, denying or skipping.
func TestAppliedTogether(t *testing.T) {
	live := scopedValidator(t,
		namespace("site-a", "shared-events."),
		namespace("site-new", ""),
		topic("site-a", "ops", "site-a.operations.001"),
	).Reader
	v := scopedValidator(t, namespace("site-a", "")) // the cache lags
	v.Live = live

	// The annotation is not in the cache yet.
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "events", "shared-events.001"), nil))
	// Nor is the Namespace.
	wantAllowed(t, review(t, v, "Buckety", admissionv1.Create, topic("site-new", "x", "site-site-new.x"), nil))
	// A denial stands when the API server agrees.
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "other", "other-events.001"), nil), "does not start")
	// The Buckety is not in the cache yet: the access is still
	// validated by its driver.
	wantDenied(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReader, nil), nil), "consumerGroupPrefix is required")
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReader, map[string]string{"consumerGroupPrefix": "site-a.reader"}), nil))

	// Without Live, the cache's answer.
	v.Live = nil
	wantDenied(t, review(t, v, "Buckety", admissionv1.Create, topic("site-a", "events", "shared-events.001"), nil), "does not start")
	wantAllowed(t, review(t, v, "BucketyAccess", admissionv1.Create,
		access("site-a", "reader", "ops", bucketyv1.RoleReader, nil), nil))
}

// sliceReader is a client.Reader that is not comparable.
type sliceReader struct {
	client.Reader
	_ []int
}

// A Namespace absent from every reader is an error, never an
// allowed name, whether Live is a separate reader, the same reader as
// Reader, or one that cannot be compared with ==.
func TestNamespaceAbsentFromEveryReader(t *testing.T) {
	empty := scopedValidator(t).Reader
	req := func(v *Validator) admission.Response {
		return review(t, v, "Buckety", admissionv1.Create, topic("site-new", "x", "site-site-new.x"), nil)
	}

	v := scopedValidator(t)
	v.Live = scopedValidator(t).Reader
	wantDenied(t, req(v), `read Namespace for its allowed name prefixes "site-new"`)

	v = scopedValidator(t)
	v.Live = v.Reader
	wantDenied(t, req(v), `read Namespace for its allowed name prefixes "site-new"`)

	v = scopedValidator(t)
	v.Reader, v.Live = sliceReader{Reader: empty}, sliceReader{Reader: empty}
	wantDenied(t, req(v), `read Namespace for its allowed name prefixes "site-new"`)

	v = scopedValidator(t)
	v.Live = nil
	wantDenied(t, req(v), `read Namespace for its allowed name prefixes "site-new"`)

	// The same reader holding the Namespace answers from it.
	v = scopedValidator(t, namespace("site-new", ""))
	v.Live = v.Reader
	wantAllowed(t, req(v))
}
