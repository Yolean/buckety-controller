package sendgrid

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// secrets is an in-memory Secret reader; an empty namespace is the
// controller's, "buckety".
type secrets map[string]map[string][]byte

func (s secrets) read(ctx context.Context, ns, name string) (map[string][]byte, error) {
	if ns == "" {
		ns = "buckety"
	}
	d, ok := s[ns+"/"+name]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
	}
	return d, nil
}

func newTestDriver(t *testing.T, cfg string, s secrets) *Driver {
	t.Helper()
	d, err := factory(json.RawMessage(cfg))
	if err != nil {
		t.Fatal(err)
	}
	registry.UseSecretReader(d, s.read)
	return d.(*Driver)
}

func config(region, active string) string {
	return `{"domain":"example.com","region":"` + region + `",
	  "keys":{"a":{"secretRef":"sendgrid-key-a"},"b":{"secretRef":{"namespace":"mail","name":"sendgrid-key-b","key":"key"}}},
	  "active":"` + active + `"}`
}

func TestConfig(t *testing.T) {
	for _, c := range []struct {
		name, cfg, want string
	}{
		{"strict", `{"domain":"example.com","region":"eu","keys":{"a":{"secretRef":"k"}},"active":"a","endpoint":"x"}`, "unknown field"},
		{"no region", `{"domain":"example.com","keys":{"a":{"secretRef":"k"}},"active":"a"}`, `"region"`},
		{"bad region", `{"domain":"example.com","region":"us","keys":{"a":{"secretRef":"k"}},"active":"a"}`, "not default or eu"},
		{"no keys", `{"domain":"example.com","region":"eu","active":"a"}`, `"keys"`},
		{"third slot", `{"domain":"example.com","region":"eu","keys":{"c":{"secretRef":"k"}},"active":"c"}`, "keys.c: the key slots are a and b"},
		{"no active", `{"domain":"example.com","region":"eu","keys":{"a":{"secretRef":"k"}}}`, `"active"`},
		{"active missing", `{"domain":"example.com","region":"eu","keys":{"a":{"secretRef":"k"}},"active":"b"}`, `active "b" is not a slot`},
		{"bad ref", `{"domain":"example.com","region":"eu","keys":{"a":{"secretRef":""}},"active":"a"}`, "keys.a.secretRef"},
		{"no domain", `{"region":"eu","keys":{"a":{"secretRef":"k"}},"active":"a"}`, `"domain"`},
	} {
		_, err := factory(json.RawMessage(c.cfg))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.want)
		}
	}
}

func TestGrantAndRotation(t *testing.T) {
	s := secrets{
		"buckety/sendgrid-key-a": {"apiKey": []byte("SG.key-a")},
		"mail/sendgrid-key-b":    {"key": []byte("SG.key-b")},
	}
	ctx := context.Background()
	req := registry.GrantRequest{BucketyName: "site-mail", AccessNamespace: "t1", AccessName: "site-mail", Role: "ReadWrite"}

	d := newTestDriver(t, config("eu", "a"), s)
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site-mail"}); err != nil {
		t.Fatal(err)
	}
	res, err := d.GrantAccess(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.SecretData["mailbox"]) != "site-mail@example.com" ||
		string(res.SecretData["endpoint"]) != "https://api.eu.sendgrid.com" ||
		string(res.SecretData["apiKey"]) != "SG.key-a" || len(res.SecretData) != 3 {
		t.Errorf("secret data: mailbox %q endpoint %q, %d keys", res.SecretData["mailbox"], res.SecretData["endpoint"], len(res.SecretData))
	}
	if res.Principal != "keys.a" || res.Scoped || res.Revocable || res.Minted ||
		res.SecretAnnotations[AnnotationKeySlot] != "a" || len(res.SecretAnnotations) != 1 {
		t.Errorf("principal %q scoped %v revocable %v annotations %v", res.Principal, res.Scoped, res.Revocable, res.SecretAnnotations)
	}

	// Rotation: the operator switches active and the controller
	// restarts, which is a new driver from the new config.
	d = newTestDriver(t, config("default", "b"), s)
	res, err = d.GrantAccess(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.SecretData["apiKey"]) != "SG.key-b" || string(res.SecretData["endpoint"]) != "https://api.sendgrid.com" ||
		res.Principal != "keys.b" || res.SecretAnnotations[AnnotationKeySlot] != "b" {
		t.Errorf("after rotation: endpoint %q principal %q slot %q", res.SecretData["endpoint"], res.Principal, res.SecretAnnotations[AnnotationKeySlot])
	}
	if err := d.RevokeAccess(ctx, "keys.a"); err != nil {
		t.Errorf("revoke: %v", err)
	}
}

func TestKeyProblems(t *testing.T) {
	ctx := context.Background()
	req := registry.GrantRequest{BucketyName: "site-mail", AccessNamespace: "t1", AccessName: "x", Role: "Writer"}
	for _, c := range []struct {
		name string
		s    secrets
		want string
	}{
		{"missing", secrets{}, "keys.a"},
		{"empty", secrets{"buckety/sendgrid-key-a": {"apiKey": nil}}, "empty"},
		{"newline", secrets{"buckety/sendgrid-key-a": {"apiKey": []byte("SG.x\n")}}, "line break"},
	} {
		d := newTestDriver(t, config("eu", "a"), c.s)
		if _, err := d.GrantAccess(ctx, req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: grant %v, want %q", c.name, err, c.want)
		}
		if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site-mail"}); err == nil {
			t.Errorf("%s: a Buckety is Ready without a usable key", c.name)
		}
	}
}

func TestRefusals(t *testing.T) {
	d := newTestDriver(t, config("eu", "a"), secrets{"buckety/sendgrid-key-a": {"apiKey": []byte("SG.k")}})
	ctx := context.Background()
	for _, c := range []struct {
		name string
		req  registry.GrantRequest
		want string
	}{
		{"selector", registry.GrantRequest{BySelector: true}, "bucketySelector"},
		{"reader", registry.GrantRequest{BucketyName: "a", Role: "Reader"}, "send-only"},
		{"name", registry.GrantRequest{BucketyName: "a..b", Role: "Writer"}, "local part"},
	} {
		if _, err := d.GrantAccess(ctx, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if in, err := d.InspectBuckety(ctx, "site-mail"); err != nil || in.Exists {
		t.Errorf("inspect: %+v %v", in, err)
	}
	if err := d.ValidateParameters(map[string]string{"x": "y"}); err == nil {
		t.Error("a parameter was accepted")
	}
	if registry.RestoresFromSecret(d) || registry.SupportsSelector(d) {
		t.Error("capabilities")
	}
}
