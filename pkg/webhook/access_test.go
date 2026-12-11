package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/config"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// scopedValidator validates against a kadm backend with per-access
// credentials, reading objs.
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
			"stream": {Name: "stream", Driver: d},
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
}

func TestDefaultAccessValidated(t *testing.T) {
	v := scopedValidator(t)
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
