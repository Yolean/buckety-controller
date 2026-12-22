package mailbridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// store is an in-memory Secret store behind the driver's reader and
// updater, with the controller's semantics (main.go): an empty
// namespace is the controller's, a missing Secret is created when
// mutate changes its data.
type store struct {
	secrets map[string]map[string][]byte
	writes  int
}

const ownNS = "buckety"

func key(ns, name string) string {
	if ns == "" {
		ns = ownNS
	}
	return ns + "/" + name
}

func (s *store) read(ctx context.Context, ns, name string) (map[string][]byte, error) {
	d, ok := s.secrets[key(ns, name)]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
	}
	out := map[string][]byte{}
	for k, v := range d {
		out[k] = v
	}
	return out, nil
}

func (s *store) update(ctx context.Context, ns, name string, mutate func(map[string][]byte) (bool, error)) error {
	d, err := s.read(ctx, ns, name)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if d == nil {
		d = map[string][]byte{}
	}
	changed, err := mutate(d)
	if err != nil || !changed {
		return err
	}
	s.secrets[key(ns, name)] = d
	s.writes++
	return nil
}

func newTestDriver(t *testing.T, cfg string, s *store) *Driver {
	t.Helper()
	raw, err := json.Marshal(json.RawMessage(cfg))
	if err != nil {
		t.Fatal(err)
	}
	d, err := factory(raw)
	if err != nil {
		t.Fatal(err)
	}
	registry.UseSecretReader(d, s.read)
	registry.UseSecretUpdater(d, s.update)
	return d.(*Driver)
}

const testConfig = `{
  "domain": "example.com",
  "endpoint": "https://mailbridge.mail.svc.cluster.local/",
  "caSecretRef": {"namespace": "mail", "name": "mailbridge-ca"},
  "accountsSecretRef": {"namespace": "mail", "name": "mailbridge-accounts"}
}`

func accounts(t *testing.T, s *store) accountsFile {
	t.Helper()
	var f accountsFile
	if err := json.Unmarshal(s.secrets["mail/mailbridge-accounts"]["accounts.json"], &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func grant(t *testing.T, d *Driver, ns, name, bucketyName string, existing map[string][]byte) registry.GrantResult {
	t.Helper()
	res, err := d.GrantAccess(context.Background(), registry.GrantRequest{
		BucketyName: bucketyName, BucketyNamespace: ns,
		AccessNamespace: ns, AccessName: name, Role: "ReadWrite",
		ExistingSecretData: existing,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestConfig(t *testing.T) {
	for _, c := range []struct {
		name, cfg, want string
	}{
		{"strict", `{"domain":"example.com","endpoint":"https://b","accountsSecretRef":"a","typo":1}`, "unknown field"},
		{"no domain", `{"endpoint":"https://b","accountsSecretRef":"a"}`, `"domain"`},
		{"http", `{"domain":"example.com","endpoint":"http://b","accountsSecretRef":"a"}`, "https URL"},
		{"no endpoint", `{"domain":"example.com","accountsSecretRef":"a"}`, `"endpoint"`},
		{"no accounts", `{"domain":"example.com","endpoint":"https://b"}`, `"accountsSecretRef"`},
		{"bad ca", `{"domain":"example.com","endpoint":"https://b","accountsSecretRef":"a","caSecretRef":{"name":""}}`, "caSecretRef"},
	} {
		_, err := factory(json.RawMessage(c.cfg))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.want)
		}
	}
	d := newTestDriver(t, `{"domain":"example.com","endpoint":"https://b","accountsSecretRef":"accounts"}`, &store{})
	if d.cfg.AccountsSecretRef.Namespace != "" || d.cfg.AccountsSecretRef.Key != "accounts.json" {
		t.Errorf("a string reference: %+v", d.cfg.AccountsSecretRef)
	}
}

func TestEnsureCreatesTheAccountsSecret(t *testing.T) {
	s := &store{secrets: map[string]map[string][]byte{}}
	d := newTestDriver(t, testConfig, s)
	ctx := context.Background()
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site-mail"}); err != nil {
		t.Fatal(err)
	}
	if got := string(s.secrets["mail/mailbridge-accounts"]["accounts.json"]); got != "{\n  \"accounts\": []\n}\n" {
		t.Errorf("accounts file %q", got)
	}
	// Steady state writes nothing.
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site-mail"}); err != nil || s.writes != 1 {
		t.Errorf("second ensure: %v, %d writes", err, s.writes)
	}
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "Site"}); err == nil {
		t.Error("an invalid local part was accepted")
	}
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site", Parameters: map[string]string{"x": "y"}}); err == nil {
		t.Error("a parameter was accepted")
	}
	// A file the bridge would refuse is reported, never overwritten.
	s.secrets["mail/mailbridge-accounts"]["accounts.json"] = []byte(`{"accounts":[{"id":"x"}]}`)
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: "site-mail"}); err == nil || !strings.Contains(err.Error(), "no senders") {
		t.Errorf("a broken file: %v", err)
	}
	if string(s.secrets["mail/mailbridge-accounts"]["accounts.json"]) != `{"accounts":[{"id":"x"}]}` {
		t.Error("a broken file was overwritten")
	}
}

func TestGrantAndRevoke(t *testing.T) {
	static := `{"accounts":[{"id":"platform/kc","sha256":"` + strings.Repeat("ab", 32) + `","senders":["no-reply@example.com"]}]}`
	s := &store{secrets: map[string]map[string][]byte{
		"mail/mailbridge-accounts": {"accounts.json": []byte(static)},
		"mail/mailbridge-ca":       {"ca.crt": []byte("PEM")},
	}}
	d := newTestDriver(t, testConfig, s)
	ctx := context.Background()

	res := grant(t, d, "t1", "site-mail", "site-mail", nil)
	key := string(res.SecretData["apiKey"])
	if !keyRE.MatchString(key) {
		t.Fatalf("key of shape %d characters", len(key))
	}
	if string(res.SecretData["mailbox"]) != "site-mail@example.com" ||
		string(res.SecretData["endpoint"]) != "https://mailbridge.mail.svc.cluster.local" ||
		string(res.SecretData["ca.crt"]) != "PEM" || len(res.SecretData) != 4 {
		t.Errorf("secret data keys %v", keysOf(res.SecretData))
	}
	if res.Principal != "t1/site-mail" || !res.Scoped || !res.Revocable || !res.Minted {
		t.Errorf("result %+v", registry.GrantResult{Principal: res.Principal, Scoped: res.Scoped, Revocable: res.Revocable, Minted: res.Minted})
	}
	f := accounts(t, s)
	if len(f.Accounts) != 2 || f.Accounts[0].ID != "platform/kc" {
		t.Fatalf("the static entry was not kept first: %+v", f.Accounts)
	}
	if a := f.Accounts[1]; a.ID != "t1/site-mail" || a.SHA256 != hashKey(key) || len(a.Senders) != 1 || a.Senders[0] != "site-mail@example.com" {
		t.Errorf("entry %+v", a)
	}

	// The next pass reuses the Secret's key and writes nothing.
	writes := s.writes
	again := grant(t, d, "t1", "site-mail", "site-mail", res.SecretData)
	if string(again.SecretData["apiKey"]) != key || again.Minted || s.writes != writes {
		t.Errorf("not idempotent: minted %v, %d writes", again.Minted, s.writes-writes)
	}

	// A second access to the same sender has a key of its own.
	other := grant(t, d, "t1", "site-mail-2", "site-mail", nil)
	if string(other.SecretData["apiKey"]) == key {
		t.Error("two accesses share a key")
	}

	// A key that is not the driver's shape is replaced.
	replaced := grant(t, d, "t1", "site-mail", "site-mail", map[string][]byte{"apiKey": []byte("short")})
	if string(replaced.SecretData["apiKey"]) == "short" || !replaced.Minted {
		t.Error("a foreign key was kept")
	}
	if accounts(t, s).Accounts[1].SHA256 != hashKey(string(replaced.SecretData["apiKey"])) {
		t.Error("the entry does not have the new key's hash")
	}

	// Another account's key is refused rather than shared.
	if _, err := d.GrantAccess(ctx, registry.GrantRequest{
		BucketyName: "site-mail", AccessNamespace: "t2", AccessName: "x", Role: "Writer",
		ExistingSecretData: map[string][]byte{"apiKey": other.SecretData["apiKey"]},
	}); err == nil || !strings.Contains(err.Error(), "t1/site-mail-2") {
		t.Errorf("a key of another account: %v", err)
	}

	// Revoke removes the entry, and again is a no-op.
	if err := d.RevokeAccess(ctx, "t1/site-mail"); err != nil {
		t.Fatal(err)
	}
	writes = s.writes
	if err := d.RevokeAccess(ctx, "t1/site-mail"); err != nil || s.writes != writes {
		t.Errorf("revoke again: %v, %d writes", err, s.writes-writes)
	}
	f = accounts(t, s)
	for _, a := range f.Accounts {
		if a.ID == "t1/site-mail" {
			t.Error("revoked entry still there")
		}
	}
	if len(f.Accounts) != 2 {
		t.Errorf("revoke touched other entries: %+v", f.Accounts)
	}

	// Restored from the Secret: the same key works again.
	back := grant(t, d, "t1", "site-mail", "site-mail", replaced.SecretData)
	if back.Minted || string(back.SecretData["apiKey"]) != string(replaced.SecretData["apiKey"]) {
		t.Error("the revoked account did not come back with the Secret's key")
	}
	if !registry.RestoresFromSecret(d) {
		t.Error("RestoresFromSecret")
	}
}

func TestRevokeDoesNotCreate(t *testing.T) {
	s := &store{secrets: map[string]map[string][]byte{}}
	d := newTestDriver(t, testConfig, s)
	if err := d.RevokeAccess(context.Background(), "t1/x"); err != nil || len(s.secrets) != 0 {
		t.Errorf("revoke without a Secret: %v, %v", err, s.secrets)
	}
}

func TestGrantRefusals(t *testing.T) {
	s := &store{secrets: map[string]map[string][]byte{}}
	d := newTestDriver(t, `{"domain":"example.com","endpoint":"https://b","accountsSecretRef":"accounts","caSecretRef":"ca"}`, s)
	ctx := context.Background()
	for _, c := range []struct {
		name string
		req  registry.GrantRequest
		want string
	}{
		{"selector", registry.GrantRequest{BySelector: true}, "bucketySelector"},
		{"reader", registry.GrantRequest{BucketyName: "a", Role: "Reader"}, "send-only"},
		{"parameter", registry.GrantRequest{BucketyName: "a", Role: "Writer", Parameters: map[string]string{"x": "y"}}, "access parameter"},
		{"name", registry.GrantRequest{BucketyName: "A", Role: "Writer"}, "local part"},
		{"ca missing", registry.GrantRequest{BucketyName: "a", Role: "Writer", AccessNamespace: "t", AccessName: "a"}, "caSecretRef"},
	} {
		if _, err := d.GrantAccess(ctx, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// The CA lives in the controller's namespace when the reference
	// is a name.
	s.secrets["buckety/ca"] = map[string][]byte{"ca.crt": []byte("PEM")}
	res := grant(t, d, "t", "a", "a", nil)
	if string(res.SecretData["ca.crt"]) != "PEM" {
		t.Error("ca.crt from the controller's namespace")
	}
	if _, ok := s.secrets["buckety/accounts"]; !ok {
		t.Error("grant did not create the accounts Secret in the controller's namespace")
	}
}

func TestInspect(t *testing.T) {
	s := &store{secrets: map[string]map[string][]byte{}}
	d := newTestDriver(t, testConfig, s)
	ctx := context.Background()
	if in, err := d.InspectBuckety(ctx, "site-mail"); err != nil || in.Exists {
		t.Errorf("no Secret: %+v %v", in, err)
	}
	s.secrets["mail/mailbridge-ca"] = map[string][]byte{"ca.crt": []byte("PEM")}
	grant(t, d, "t1", "a", "site-mail", nil)
	if in, err := d.InspectBuckety(ctx, "site-mail"); err != nil || !in.Exists || in.Empty {
		t.Errorf("a sender with an account: %+v %v", in, err)
	}
	if in, err := d.InspectBuckety(ctx, "other"); err != nil || in.Exists {
		t.Errorf("another sender: %+v %v", in, err)
	}
	// A domain-wide platform account is not a Buckety's sender.
	s.secrets["mail/mailbridge-accounts"]["accounts.json"] = []byte(`{"accounts":[{"id":"p","sha256":"` + strings.Repeat("cd", 32) + `","senders":["example.com"]}]}`)
	if in, err := d.InspectBuckety(ctx, "other"); err != nil || in.Exists {
		t.Errorf("a domain sender: %+v %v", in, err)
	}
}

func TestValidation(t *testing.T) {
	d := newTestDriver(t, testConfig, &store{})
	if err := registry.ValidateAccess(d, registry.AccessRequest{Role: "Reader"}); err == nil {
		t.Error("Reader accepted")
	}
	if err := registry.ValidateAccess(d, registry.AccessRequest{Role: "Writer"}); err != nil {
		t.Error(err)
	}
	if err := d.ValidateParameters(map[string]string{"a": "b"}); err == nil {
		t.Error("parameter accepted")
	}
	if err := d.ValidateUpdateParameters(nil, map[string]string{"a": "b"}); err == nil {
		t.Error("parameter accepted on update")
	}
	if err := d.ValidateAccessParameters(map[string]string{"a": "b"}); err == nil {
		t.Error("access parameter accepted")
	}
}

func keysOf(m map[string][]byte) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}
