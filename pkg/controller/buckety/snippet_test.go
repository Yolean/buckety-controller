package buckety

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// snippetDriver reports drift through OnSnippetDrift, or fails with
// an ErrSnippet.
type snippetDriver struct {
	provisioningDriver
	drift    []string
	snippet  bool
	required []string
}

func (s *snippetDriver) EnsureBuckety(_ context.Context, req registry.EnsureRequest) error {
	if s.snippet {
		return &registry.ErrSnippet{Err: errors.New("realm-snippets/base.json: $.a: ${nope}: unknown placeholder")}
	}
	if req.OnSnippetDrift != nil {
		req.OnSnippetDrift(s.drift)
	}
	return nil
}

func (s *snippetDriver) RequiredParameters() []string { return s.required }

func snippetGauge(t *testing.T, ns, name string) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	go func() { snippetDrift.Collect(ch); close(ch) }()
	v := -1.0
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		l := map[string]string{}
		for _, p := range d.GetLabel() {
			l[p.GetName()] = p.GetValue()
		}
		if l["namespace"] == ns && l["buckety"] == name {
			v = d.GetGauge().GetValue()
		}
	}
	return v
}

// Snippet drift is a condition, an Event on its transition and a
// gauge, and leaves Ready True; it clears when the driver reports
// none.
func TestSnippetDriftIsAReportNotAFailure(t *testing.T) {
	const ns = "snippet-drift"
	drv := &snippetDriver{drift: []string{`displayName: realm "x", snippets "y"`}}
	r, cl, rec := newObservabilityReconciler(t, drv, observedBuckety(ns, "shop"))
	key := types.NamespacedName{Namespace: ns, Name: "shop"}
	req := reconcile.Request{NamespacedName: key}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	var got bucketyv1.Buckety
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "SnippetDrift")
	if c == nil || c.Status != "True" || !strings.Contains(c.Message, "displayName") {
		t.Fatalf("SnippetDrift condition %+v", c)
	}
	if !meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") {
		t.Error("snippet drift must not take the Buckety out of Ready")
	}
	n := 0
	for _, e := range drainEvents(rec) {
		if strings.HasPrefix(e, "Normal SnippetDrift ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("SnippetDrift events %d, want 1 (on the transition only)", n)
	}
	if v := snippetGauge(t, ns, "shop"); v != 1 {
		t.Errorf("gauge %v, want 1", v)
	}

	drv.drift = nil
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(got.Status.Conditions, "SnippetDrift") != nil {
		t.Error("SnippetDrift not cleared")
	}
	if v := snippetGauge(t, ns, "shop"); v != 0 {
		t.Errorf("gauge %v, want 0", v)
	}
}

func TestSnippetErrorReason(t *testing.T) {
	drv := &snippetDriver{snippet: true}
	r, cl, _ := newObservabilityReconciler(t, drv, observedBuckety("snippet-err", "shop"))
	key := types.NamespacedName{Namespace: "snippet-err", Name: "shop"}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err == nil {
		t.Fatal("a snippet error is retried with backoff")
	}
	var got bucketyv1.Buckety
	if err := cl.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if c == nil || c.Reason != "SnippetError" || !strings.Contains(c.Message, "base.json") {
		t.Fatalf("Ready %+v", c)
	}
}

func TestRequiredParameters(t *testing.T) {
	drv := &snippetDriver{required: []string{"realm"}}
	r, cl, _ := newObservabilityReconciler(t, drv, observedBuckety("required", "shop"))
	key := types.NamespacedName{Namespace: "required", Name: "shop"}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var got bucketyv1.Buckety
	if err := cl.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if c == nil || c.Reason != "InvalidParameters" || !strings.Contains(c.Message, "parameters.realm is required") {
		t.Fatalf("Ready %+v", c)
	}
}
