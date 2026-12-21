package main

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The updater creates a missing Secret only when mutate changes it,
// updates an existing one, writes nothing when nothing changed,
// mutates again after a conflicting write, and resolves the empty
// namespace to the controller's.
func TestSecretUpdater(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	conflicts := 1
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), errors.New("changed"))
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	ctx := context.Background()
	update := secretUpdater(cl, cl, "buckety")
	key := client.ObjectKey{Namespace: "buckety", Name: "accounts"}

	if err := update(ctx, "", "accounts", func(map[string][]byte) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	var s corev1.Secret
	if err := cl.Get(ctx, key, &s); !apierrors.IsNotFound(err) {
		t.Fatalf("created without a change: %v", err)
	}

	if err := update(ctx, "", "accounts", func(d map[string][]byte) (bool, error) {
		d["f"] = []byte("1")
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, &s); err != nil || string(s.Data["f"]) != "1" || s.Labels["app.kubernetes.io/managed-by"] != "buckety-controller" {
		t.Fatalf("create: %v %v", err, s.Labels)
	}

	calls := 0
	if err := update(ctx, "buckety", "accounts", func(d map[string][]byte) (bool, error) {
		calls++
		d["f"] = []byte("2")
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, &s); err != nil || string(s.Data["f"]) != "2" || calls != 2 {
		t.Errorf("update after a conflict: %v, %q, %d calls", err, s.Data["f"], calls)
	}

	rv := s.ResourceVersion
	if err := update(ctx, "buckety", "accounts", func(map[string][]byte) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, &s); err != nil || s.ResourceVersion != rv {
		t.Errorf("an unchanged Secret was written: %v", err)
	}

	if err := secretUpdater(cl, cl, "")(ctx, "", "x", func(map[string][]byte) (bool, error) { return true, nil }); !errors.Is(err, errOwnNamespace) {
		t.Errorf("unknown own namespace: %v", err)
	}
}
