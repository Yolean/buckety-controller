package mail

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

func intp(i int) *int { return &i }

func TestSenderValidate(t *testing.T) {
	for _, c := range []struct {
		name string
		s    Sender
		want string
	}{
		{"ok", Sender{Domain: "example.com"}, ""},
		{"subdomain", Sender{Domain: "mail.example.com"}, ""},
		{"missing", Sender{}, `missing required field "domain"`},
		{"uppercase", Sender{Domain: "Example.com"}, "not a lowercase DNS name"},
		{"single label", Sender{Domain: "localhost"}, "not a lowercase DNS name"},
		{"with at", Sender{Domain: "a@example.com"}, "not a lowercase DNS name"},
		{"bad pattern", Sender{Domain: "example.com", LocalPart: &LocalPart{Pattern: "("}}, "localPart: pattern"},
		{"negative length", Sender{Domain: "example.com", LocalPart: &LocalPart{MinLength: intp(-1)}}, "localPart: minLength -1 is negative"},
	} {
		err := c.s.Validate()
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.want)
		}
	}
}

func TestValidateResourceName(t *testing.T) {
	plain := Sender{Domain: "example.com"}
	constrained := Sender{Domain: "example.com", LocalPart: &LocalPart{Pattern: `^t1-`, MaxLength: intp(20)}}
	listed := Sender{Domain: "example.com", LocalPart: &LocalPart{Enum: []string{"noreply", "info"}}}
	for _, s := range []*Sender{&plain, &constrained, &listed} {
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		s    *Sender
		name string
		want string
	}{
		{&plain, "site-mail", ""},
		{&plain, "no.reply", ""},
		{&plain, "a_b+c", ""},
		{&plain, "Site", "lowercase"},
		{&plain, ".a", "single dots"},
		{&plain, "a.", "single dots"},
		{&plain, "a..b", "single dots"},
		{&plain, "a@b", "lowercase"},
		{&plain, "", "lowercase"},
		{&plain, strings.Repeat("a", 65), "more than a mail address takes"},
		{&constrained, "t1-site", ""},
		{&constrained, "t2-site", "not allowed by the backend's localPart"},
		{&constrained, "t1-" + strings.Repeat("a", 20), "not allowed by the backend's localPart"},
		{&listed, "info", ""},
		{&listed, "sales", "not allowed by the backend's localPart"},
	} {
		err := c.s.ValidateResourceName(c.name)
		if c.want == "" && err != nil {
			t.Errorf("%q: %v", c.name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%q: error %v, want %q", c.name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "parameters.") {
			t.Errorf("%q: the error names a parameter, the local part is none: %v", c.name, err)
		}
	}
	if got := plain.Mailbox("site-mail"); got != "site-mail@example.com" {
		t.Errorf("Mailbox: %q", got)
	}
}

func TestValidateParametersAndAccess(t *testing.T) {
	if err := ValidateParameters(nil); err != nil {
		t.Error(err)
	}
	if err := ValidateParameters(map[string]string{"from": "x"}); err == nil || !strings.Contains(err.Error(), "unknown parameter from") {
		t.Errorf("a parameter was accepted: %v", err)
	}
	for role, ok := range map[string]bool{"": true, "Writer": true, "ReadWrite": true, "Reader": false, "Admin": false} {
		err := ValidateAccess(registry.AccessRequest{Role: role})
		if ok != (err == nil) {
			t.Errorf("role %q: %v", role, err)
		}
	}
	if err := ValidateAccess(registry.AccessRequest{Role: "Writer", Parameters: map[string]string{"x": "y"}}); err == nil {
		t.Error("an access parameter was accepted")
	}
}

func TestSecretRefUnmarshal(t *testing.T) {
	for _, c := range []struct {
		in   string
		want SecretRef
		err  bool
	}{
		{`"sendgrid-key-a"`, SecretRef{Name: "sendgrid-key-a"}, false},
		{`{"namespace":"mail","name":"accounts"}`, SecretRef{Namespace: "mail", Name: "accounts"}, false},
		{`{"name":"ca","key":"tls.crt"}`, SecretRef{Name: "ca", Key: "tls.crt"}, false},
		{`{"name":"ca","typo":"x"}`, SecretRef{}, true},
		{`3`, SecretRef{}, true},
	} {
		var r SecretRef
		err := json.Unmarshal([]byte(c.in), &r)
		if c.err != (err != nil) || (!c.err && r != c.want) {
			t.Errorf("%s: %+v, %v", c.in, r, err)
		}
	}
	r := SecretRef{Name: "x"}
	if err := r.Complete("f", "apiKey"); err != nil || r.Key != "apiKey" {
		t.Errorf("Complete: %+v %v", r, err)
	}
	if r.String() != "x[apiKey]" {
		t.Errorf("String: %s", r)
	}
	bad := SecretRef{Name: "Bad_Name"}
	if err := bad.Complete("keys.a.secretRef", "apiKey"); err == nil || !strings.Contains(err.Error(), "keys.a.secretRef") {
		t.Errorf("a bad name was accepted: %v", err)
	}
}

func TestSecretCache(t *testing.T) {
	reads := 0
	value := "v1"
	var fail error
	var c SecretCache
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	c.Use(func(ctx context.Context, ns, name string) (map[string][]byte, error) {
		reads++
		if fail != nil {
			return nil, fail
		}
		return map[string][]byte{"k": []byte(value), "empty": nil}, nil
	})
	ctx := context.Background()
	ref := SecretRef{Name: "s", Key: "k"}
	if v, err := c.Value(ctx, ref); err != nil || string(v) != "v1" {
		t.Fatalf("%s %v", v, err)
	}
	value = "v2"
	if v, _ := c.Value(ctx, ref); string(v) != "v1" || reads != 1 {
		t.Errorf("read again within the TTL: %s, %d reads", v, reads)
	}
	now = now.Add(SecretTTL)
	if v, _ := c.Value(ctx, ref); string(v) != "v2" || reads != 2 {
		t.Errorf("not read again after the TTL: %s, %d reads", v, reads)
	}
	if _, err := c.Value(ctx, SecretRef{Name: "s", Key: "empty"}); err == nil {
		t.Error("an empty key was accepted")
	}
	fail = errors.New("forbidden")
	now = now.Add(SecretTTL)
	if _, err := c.Value(ctx, ref); err == nil || !strings.Contains(err.Error(), "s[k]") {
		t.Errorf("read failure: %v", err)
	}
	fail = nil
	if v, err := c.Value(ctx, ref); err != nil || string(v) != "v2" {
		t.Errorf("a failure was kept: %s %v", v, err)
	}
}
