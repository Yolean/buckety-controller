package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

var testSnippets = map[string]string{
	"base.json": `{
  "realm": "${name}",
  "enabled": true,
  "displayName": "Realm of ${namespace}",
  "passwordPolicy": "length(${parameters['passwordMinLength']}) and digits(1)",
  "accessTokenLifespan": "${parameters['tokenLifespan']}",
  "attributes": {"frontendUrl": "https://${backend.host}"},
  "clients": [
    {"clientId": "${name}-openid", "publicClient": false, "redirectUris": "${parameters['redirectUris']}",
     "name": "$${client_account}"}
  ]
}`,
	"secure.json": `{"bruteForceProtected": true, "clients": [{"clientId": "spa", "publicClient": true}]}`,
	"20-oauth2.json": `{
  "clients": [{"clientId": "oauth2-proxy", "secret": null}],
  "roles": {"realm": [{"name": "support"}], "client": {"oauth2-proxy": [{"name": "viewer"}]}}
}`,
	"99-support-group.json": `{"groups": [{"name": "support"}], "users": [{"username": "Agent"}], "identityProviders": [{"alias": "corp"}]}`,
	"dev-users.json":        `{"users": [{"username": "Agent", "email": "agent@example.com"}]}`,
	"bad-feature.json":      `{"clients": [], "smtpServer": {}}`,
	"skip.json":             `{"clients": [], "ifResourceExists": "OVERWRITE"}`,
	"fixed-name.json":       `{"realm": "shop"}`,
	"unknown.json":          `{"name": "${client_account}"}`,
	"array.json":            `[]`,
	"dup.json":              `{"a": 1, "a": 2}`,
}

const testConfig = `
url: %s
clientId: ${KC_TEST_CLIENT_ID}
clientSecret: ${KC_TEST_CLIENT_SECRET}
snippets:
  configMap: realm-snippets
  parameters:
    passwordMinLength:
      type: integer
      minimum: 8
      maximum: 128
    tokenLifespan:
      type: integer
    redirectUris:
      type: stringList
      pattern: '^https://'
`

type testEnv struct {
	f       *fakeKeycloak
	d       *Driver
	cmReads int
}

func newTestEnv(t *testing.T, extra string) *testEnv {
	t.Helper()
	f := newFakeKeycloak(t)
	t.Setenv("KC_TEST_CLIENT_ID", fakeClientID)
	t.Setenv("KC_TEST_CLIENT_SECRET", fakeClientSecret)
	raw := strings.Replace(testConfig, "%s", f.srv.URL, 1) + extra
	drv, err := factory(json.RawMessage(yamlToJSON(t, raw)))
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{f: f, d: drv.(*Driver)}
	registry.UseConfigMapReader(env.d, func(ctx context.Context, name string) (map[string]string, error) {
		env.cmReads++
		if name != "realm-snippets" {
			return nil, errors.New("not found")
		}
		return testSnippets, nil
	})
	registry.UseBackendDefaults(env.d, map[string]string{"host": "login.example.com"})
	return env
}

func yamlToJSON(t *testing.T, y string) []byte {
	t.Helper()
	// The controller hands drivers the config block as JSON; the
	// driver's strict decode accepts YAML too, so tests use YAML.
	return []byte(y)
}

func params(extra map[string]string) map[string]string {
	p := map[string]string{
		"realm":             "base.json,secure.json",
		"passwordMinLength": "12",
		"tokenLifespan":     "300",
		"redirectUris":      "https://a.example.com/*,https://b.example.com/*",
	}
	for k, v := range extra {
		if v == "" {
			delete(p, k)
			continue
		}
		p[k] = v
	}
	return p
}

type recorder struct {
	changes []registry.Change
	drift   [][]string
	drifted bool
}

func (env *testEnv) ensure(t *testing.T, name string, p map[string]string) (*recorder, error) {
	t.Helper()
	rec := &recorder{}
	err := env.d.EnsureBuckety(context.Background(), registry.EnsureRequest{
		Name: name, Parameters: p, Namespace: "tenant1", BucketyName: "shop",
		OnChange:       func(c registry.Change) { rec.changes = append(rec.changes, c) },
		OnSnippetDrift: func(d []string) { rec.drifted = true; rec.drift = append(rec.drift, d) },
	})
	return rec, err
}

func TestEnsureCreatesRealmFromSnippets(t *testing.T) {
	env := newTestEnv(t, "")
	rec, err := env.ensure(t, "tenant1-shop", params(map[string]string{"features": "20-oauth2.json,99-support-group.json"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := env.f.writes(); !reflect.DeepEqual(got, []string{
		"POST /admin/realms",
		"POST /admin/realms/tenant1-shop/partialImport",
		"POST /admin/realms/tenant1-shop/partialImport",
	}) {
		t.Errorf("writes: %v", got)
	}
	created := env.f.created[0]
	b, _ := json.Marshal(created)
	for _, want := range []string{
		`"realm":"tenant1-shop"`,
		`"passwordPolicy":"length(12) and digits(1)"`,
		`"accessTokenLifespan":300`,
		`"displayName":"Realm of tenant1"`,
		`"redirectUris":["https://a.example.com/*","https://b.example.com/*"]`,
		`"name":"${client_account}"`,
		`"clientId":"tenant1-shop-openid"`,
		`{"clientId":"spa","publicClient":true}`,
		`"frontendUrl":"https://login.example.com"`,
		`"bruteForceProtected":true`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("created realm lacks %s:\n%s", want, b)
		}
	}
	if len(rec.changes) != 0 {
		t.Errorf("a created realm reports no changes, got %v", rec.changes)
	}
	r := env.f.realms["tenant1-shop"]
	if r.client("oauth2-proxy") == nil || !contains(r.groups, "support") || !contains(r.users, "agent") || !contains(r.idps, "corp") || !contains(r.realmRoles, "support") {
		t.Errorf("features not imported: %+v", r)
	}

	// Steady state: nothing written, nothing drifts.
	env.f.resetCalls()
	rec, err = env.ensure(t, "tenant1-shop", params(map[string]string{"features": "20-oauth2.json,99-support-group.json"}))
	if err != nil {
		t.Fatal(err)
	}
	if w := env.f.writes(); len(w) != 0 {
		t.Errorf("steady state wrote %v", w)
	}
	if len(rec.changes) != 0 || !rec.drifted || len(rec.drift[0]) != 0 {
		t.Errorf("steady state: changes %v drift %v", rec.changes, rec.drift)
	}
}

func TestEnsureImportsMissingFeatures(t *testing.T) {
	env := newTestEnv(t, "")
	if _, err := env.ensure(t, "tenant1-shop", params(nil)); err != nil {
		t.Fatal(err)
	}
	env.f.resetCalls()
	rec, err := env.ensure(t, "tenant1-shop", params(map[string]string{"features": "20-oauth2.json"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.changes) != 1 || rec.changes[0].Reason != ReasonFeatureImported || rec.changes[0].Parameter != "features" ||
		!strings.HasPrefix(rec.changes[0].New, "20-oauth2.json (client oauth2-proxy, realm role support, client role oauth2-proxy/viewer)") {
		t.Errorf("changes: %+v", rec.changes)
	}
	// A client deleted out of band comes back, with a new secret.
	r := env.f.realms["tenant1-shop"]
	old := r.client("oauth2-proxy")["secret"]
	for i, c := range r.clients {
		if c["clientId"] == "oauth2-proxy" {
			r.clients = append(r.clients[:i], r.clients[i+1:]...)
			break
		}
	}
	rec, err = env.ensure(t, "tenant1-shop", params(map[string]string{"features": "20-oauth2.json"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.changes) != 1 || r.client("oauth2-proxy") == nil || r.client("oauth2-proxy")["secret"] == old {
		t.Errorf("deleted client not restored: %+v", rec.changes)
	}
}

// Keycloak finds such a realm's users by username, and shows the email as
// their username.
func TestEnsureFindsUsersOfEmailAsUsernameRealm(t *testing.T) {
	env := newTestEnv(t, "")
	p := params(map[string]string{"features": "dev-users.json"})
	if _, err := env.ensure(t, "tenant1-shop", p); err != nil {
		t.Fatal(err)
	}
	env.f.realms["tenant1-shop"].rep["registrationEmailAsUsername"] = true
	rec, err := env.ensure(t, "tenant1-shop", p)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.changes) != 0 {
		t.Errorf("imported again: %+v", rec.changes)
	}
}

func TestEnsureReportsDriftNotFixes(t *testing.T) {
	env := newTestEnv(t, "")
	if _, err := env.ensure(t, "tenant1-shop", params(nil)); err != nil {
		t.Fatal(err)
	}
	env.f.realms["tenant1-shop"].rep["displayName"] = "Changed by hand"
	env.f.resetCalls()
	rec, err := env.ensure(t, "tenant1-shop", params(map[string]string{"passwordMinLength": "14"}))
	if err != nil {
		t.Fatal(err)
	}
	if w := env.f.writes(); len(w) != 0 {
		t.Errorf("drift must not be fixed, wrote %v", w)
	}
	want := []string{
		`displayName: realm "Changed by hand", snippets "Realm of tenant1"`,
		`passwordPolicy: realm "length(12) and digits(1)", snippets "length(14) and digits(1)"`,
	}
	if len(rec.drift) != 1 || !reflect.DeepEqual(rec.drift[0], want) {
		t.Errorf("drift %q, want %q", rec.drift, want)
	}
}

func TestEnsureSnippetErrors(t *testing.T) {
	env := newTestEnv(t, "")
	for _, c := range []struct {
		name string
		p    map[string]string
		want string
	}{
		{"missing key", params(map[string]string{"realm": "nope.json"}), "realm-snippets/nope.json: no such key"},
		{"fixed realm name", params(map[string]string{"realm": "base.json,fixed-name.json"}), `set "realm" to shop, but the realm is "tenant1-shop"`},
		{"feature with realm keys", params(map[string]string{"features": "bad-feature.json"}), `"smtpServer" is not one`},
		{"feature sets ifResourceExists", params(map[string]string{"features": "skip.json"}), `"ifResourceExists" is not one`},
		{"unescaped keycloak placeholder", params(map[string]string{"realm": "unknown.json"}), "realm-snippets/unknown.json: $.name: ${client_account}: unknown placeholder"},
		{"not an object", params(map[string]string{"realm": "array.json"}), "must be a JSON object"},
		{"duplicate keys", params(map[string]string{"realm": "dup.json"}), `key "a" appears twice`},
		{"declared without value", params(map[string]string{"tokenLifespan": ""}), `parameter "tokenLifespan" has no value`},
		{"no realm", map[string]string{}, "parameters.realm is required"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := env.ensure(t, "tenant1-shop", c.p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if !registry.IsSnippetError(err) {
				t.Errorf("%v is not an ErrSnippet", err)
			}
		})
	}
	if len(env.f.writes()) != 0 {
		t.Errorf("snippets that did not render reached Keycloak: %v", env.f.writes())
	}
	if env.cmReads != 1 {
		t.Errorf("the ConfigMap is cached for a minute; read %d times", env.cmReads)
	}
}

func TestEnsureCreateConflictIsExisting(t *testing.T) {
	env := newTestEnv(t, "")
	// The realm appears between the lookup and the create: the fake
	// answers 404 to the first GET only, then 409 to the create.
	env.f.realms["tenant1-shop"] = env.f.builtinRealm("tenant1-shop", map[string]any{"realm": "tenant1-shop", "enabled": true})
	env.f.hidden["tenant1-shop"] = true
	rec, err := env.ensure(t, "tenant1-shop", params(map[string]string{"features": "20-oauth2.json"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(env.f.created) != 0 {
		t.Error("an existing realm was created again")
	}
	if len(rec.changes) != 1 || !rec.drifted {
		t.Errorf("the existing realm's pass: changes %v drift %v", rec.changes, rec.drift)
	}
}

func TestInspect(t *testing.T) {
	env := newTestEnv(t, "")
	ctx := context.Background()
	if got, err := env.d.InspectBuckety(ctx, "absent"); err != nil || got.Exists {
		t.Fatalf("absent: %+v %v", got, err)
	}
	env.f.realms["empty"] = env.f.builtinRealm("empty", map[string]any{"realm": "empty"})
	if got, err := env.d.InspectBuckety(ctx, "empty"); err != nil || !got.Exists || !got.Empty {
		t.Errorf("empty: %+v %v", got, err)
	}
	for name, fill := range map[string]func(r *fakeRealm){
		"user":       func(r *fakeRealm) { r.users = []string{"u"} },
		"client":     func(r *fakeRealm) { r.clients = append(r.clients, map[string]any{"id": "x", "clientId": "app"}) },
		"idp":        func(r *fakeRealm) { r.idps = []string{"corp"} },
		"federation": func(r *fakeRealm) { r.federation = 1 },
	} {
		r := env.f.builtinRealm(name, map[string]any{"realm": name})
		fill(r)
		env.f.realms[name] = r
		if got, err := env.d.InspectBuckety(ctx, name); err != nil || !got.Exists || got.Empty {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	env.f.forbid["theirs"] = true
	if got, err := env.d.InspectBuckety(ctx, "theirs"); err != nil || !got.Exists || got.Empty {
		t.Errorf("forbidden: %+v %v", got, err)
	}
	if _, err := env.d.InspectBuckety(ctx, "master"); err == nil {
		t.Error("master must be refused")
	}
}

func TestDelete(t *testing.T) {
	env := newTestEnv(t, "")
	ctx := context.Background()
	if _, err := env.ensure(t, "tenant1-shop", params(nil)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := env.d.DeleteBuckety(ctx, registry.DeleteRequest{Name: "tenant1-shop"}); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	if env.f.realms["tenant1-shop"] != nil {
		t.Error("realm not deleted")
	}
	if err := env.d.DeleteBuckety(ctx, registry.DeleteRequest{Name: "master"}); err == nil {
		t.Error("deleting master must be refused")
	}
}

func (env *testEnv) grant(t *testing.T, clientID, role string, p map[string]string) (registry.GrantResult, error) {
	t.Helper()
	return env.d.GrantAccess(context.Background(), registry.GrantRequest{
		BucketyName: "tenant1-shop", BucketyNamespace: "tenant1", BucketyParameters: p,
		AccessNamespace: "tenant1", AccessName: "shop-openid", Role: role,
		Parameters: map[string]string{"clientId": clientID},
	})
}

func TestGrant(t *testing.T) {
	env := newTestEnv(t, "")
	p := params(map[string]string{"features": "20-oauth2.json"})
	if _, err := env.ensure(t, "tenant1-shop", p); err != nil {
		t.Fatal(err)
	}
	res, err := env.grant(t, "${name}-openid", "Reader", p)
	if err != nil {
		t.Fatal(err)
	}
	secret := env.f.realms["tenant1-shop"].client("tenant1-shop-openid")["secret"].(string)
	want := map[string]string{
		"realm":        "tenant1-shop",
		"issuer":       "http://kc.internal/realms/tenant1-shop",
		"clientId":     "tenant1-shop-openid",
		"clientSecret": secret,
	}
	got := map[string]string{}
	for k, v := range res.SecretData {
		got[k] = string(v)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("secret data %v, want %v", got, want)
	}
	if res.Principal != "tenant1-shop/tenant1-shop-openid" || res.Scoped || res.Revocable || res.Minted {
		t.Errorf("result %+v", res)
	}
	// A feature's client works too.
	if _, err := env.grant(t, "oauth2-proxy", "Reader", p); err != nil {
		t.Error(err)
	}
	for _, c := range []struct{ clientID, role, want string }{
		{"admin-cli", "Reader", "not defined by the Buckety's realm or feature snippets"},
		{"spa", "Reader", "not confidential"},
		{"${name}-openid", "Writer", `role "Writer" is not supported`},
		{"${name}-openid", "ReadWrite", `role "ReadWrite" is not supported`},
		{"", "Reader", "parameters.clientId is required"},
		{"${label['x']}", "Reader", "unknown placeholder"},
	} {
		if _, err := env.grant(t, c.clientID, c.role, p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("grant %s as %s: %v, want %q", c.clientID, c.role, err, c.want)
		}
	}
	// A client the snippets define but Keycloak lacks (deleted out of
	// band, before the Buckety's next pass restores it).
	r := env.f.realms["tenant1-shop"]
	r.clients = r.clients[:len(r.clients)-1]
	if _, err := env.grant(t, "oauth2-proxy", "Reader", p); err == nil || !strings.Contains(err.Error(), `has no client "oauth2-proxy"`) {
		t.Errorf("missing client: %v", err)
	}
	if err := env.d.RevokeAccess(context.Background(), res.Principal); err != nil {
		t.Error(err)
	}
}

func TestGrantIssuerOverride(t *testing.T) {
	env := newTestEnv(t, "issuerBaseUrl: https://login.example.com/\n")
	p := params(nil)
	if _, err := env.ensure(t, "tenant1-shop", p); err != nil {
		t.Fatal(err)
	}
	res, err := env.grant(t, "tenant1-shop-openid", "Reader", p)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.SecretData["issuer"]); got != "https://login.example.com/realms/tenant1-shop" {
		t.Errorf("issuer %q", got)
	}
}

func TestValidateParameters(t *testing.T) {
	env := newTestEnv(t, "")
	for _, c := range []struct {
		p    map[string]string
		want string
	}{
		{params(nil), ""},
		{map[string]string{"realm": "a.json, b.json"}, "not a ConfigMap key"},
		{map[string]string{"realm": "a.json,,b.json"}, "empty entry"},
		{map[string]string{"features": "a.json,a.json"}, "twice"},
		{map[string]string{"realm": ""}, "empty"},
		{map[string]string{"nope": "x"}, `unknown parameter "nope" (keycloak accepts realm, features and the parameters the backend declares in snippets.parameters: passwordMinLength, redirectUris, tokenLifespan)`},
		{map[string]string{"passwordMinLength": "4"}, "parameters.passwordMinLength: 4 is below the minimum 8"},
		{map[string]string{"redirectUris": "http://x"}, "parameters.redirectUris: item 0"},
	} {
		err := env.d.ValidateParameters(c.p)
		if c.want == "" {
			if err != nil {
				t.Errorf("%v: %v", c.p, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.p, err, c.want)
		}
	}
	if err := registry.CheckRequiredParameters(env.d, map[string]string{"features": "a.json"}); err == nil {
		t.Error("realm is required")
	}
	for _, n := range []string{"tenant1-shop", "a.b_c", "A1"} {
		if err := env.d.ValidateResourceName(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"master", "-x", "a/b", "a b", strings.Repeat("a", 256)} {
		if err := env.d.ValidateResourceName(n); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
}

func TestUpdateWarnings(t *testing.T) {
	env := newTestEnv(t, "")
	old := params(map[string]string{"features": "a.json,b.json"})
	same := registry.UpdateWarnings(env.d, old, old)
	if len(same) != 0 {
		t.Errorf("no change, warnings %v", same)
	}
	got := strings.Join(registry.UpdateWarnings(env.d, old, params(map[string]string{
		"realm": "base.json", "passwordMinLength": "14", "features": "b.json,c.json",
	})), "\n")
	for _, want := range []string{"parameters.realm changed", "parameters passwordMinLength changed", "no longer lists a.json: removing a feature removes nothing"} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings lack %q:\n%s", want, got)
		}
	}
	if err := env.d.ValidateUpdateParameters(old, params(map[string]string{"realm": "secure.json"})); err != nil {
		t.Errorf("a realm change is accepted with a warning: %v", err)
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("KC_ID", "buckety")
	t.Setenv("KC_SECRET", "x")
	base := "url: https://kc.example\nclientId: ${KC_ID}\nclientSecret: ${KC_SECRET}\nsnippets:\n  configMap: realm-snippets\n"
	c, err := decodeConfig(json.RawMessage(base + "caSecret: {namespace: keycloak, name: tls}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientID != "buckety" || c.CASecret.Key != "ca.crt" {
		t.Errorf("decoded %+v", c)
	}
	for _, bad := range []struct{ yaml, want string }{
		{"clientId: a\nclientSecret: b\nsnippets: {configMap: x}\n", `missing required field "url"`},
		{"url: https://kc\nclientId: a\nclientSecret: b\n", `missing required field "snippets.configMap"`},
		{"url: kc:8080\nclientId: a\nclientSecret: b\nsnippets: {configMap: x}\n", "must be an http or https URL"},
		{"url: https://kc\nclientId: a\nclientSecret: ${KC_UNSET_VAR}\nsnippets: {configMap: x}\n", "KC_UNSET_VAR"},
		{base + "unknown: 1\n", "unknown field"},
		{base + "  parameters:\n    realm: {type: string}\n", "driver's own parameters"},
		{base + "  parameters:\n    x: {type: object}\n", `snippets.parameters.x: type "object"`},
		{base + "  parameters:\n    x: {type: integer, pattern: '^1'}\n", "takes no pattern"},
		{base + "  parameters:\n    \"a'b\": {type: string}\n", "a declared key is"},
		{base + "issuerBaseUrl: login.example.com\n", "issuerBaseUrl"},
	} {
		if _, err := decodeConfig(json.RawMessage(bad.yaml)); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%q: %v, want %q", bad.yaml, err, bad.want)
		}
	}
}

// The token is cached, and a refused one is replaced once.
func TestTokenReuse(t *testing.T) {
	env := newTestEnv(t, "")
	for i := 0; i < 3; i++ {
		if _, err := env.d.InspectBuckety(context.Background(), "absent"); err != nil {
			t.Fatal(err)
		}
	}
	if env.f.tokens != 1 {
		t.Errorf("tokens fetched %d, want 1", env.f.tokens)
	}
	env.d.conn.token = "stale"
	if _, err := env.d.InspectBuckety(context.Background(), "absent"); err != nil {
		t.Fatal(err)
	}
	if env.f.tokens != 2 {
		t.Errorf("a refused token is replaced: tokens %d", env.f.tokens)
	}
}

func TestSchemasInSync(t *testing.T) {
	env := newTestEnv(t, "")
	for _, c := range []struct {
		file  string
		check func(key string) error
	}{
		{"schema/v0.1/parameters.schema.json", func(k string) error {
			if err := env.d.ValidateParameters(map[string]string{k: "x.json"}); err != nil && strings.Contains(err.Error(), "unknown parameter") {
				return err
			}
			return nil
		}},
		{"schema/v0.1/access-parameters.schema.json", func(k string) error {
			if err := env.d.ValidateAccessParameters(map[string]string{k: "x"}); err != nil && strings.Contains(err.Error(), "unknown access parameter") {
				return err
			}
			return nil
		}},
	} {
		raw, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if len(s.Properties) == 0 {
			t.Errorf("%s has no properties", c.file)
		}
		for k := range s.Properties {
			if err := c.check(k); err != nil {
				t.Errorf("%s: property %q: %v", c.file, k, err)
			}
		}
	}
}
