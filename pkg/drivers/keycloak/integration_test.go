package keycloak

// Integration test against a real Keycloak, skipped unless
// BUCKETY_KEYCLOAK_TEST_URL is set. The controller's client is a
// confidential client in the master realm whose service account holds
// create-realm only, as in docs/keycloak.md (the e2e backing service's
// bootstrap Job makes one):
//
//	kubectl -n keycloak port-forward svc/keycloak 18080:8080 &
//	BUCKETY_KEYCLOAK_TEST_URL=http://127.0.0.1:18080 \
//	BUCKETY_KEYCLOAK_TEST_CLIENT_ID=buckety \
//	BUCKETY_KEYCLOAK_TEST_CLIENT_SECRET=... \
//	  go test ./pkg/drivers/keycloak -run TestIntegration -v -count=1
//
// The test creates realms named after a random run id and deletes
// them at the end. It never prints a secret.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

var integrationSnippets = map[string]string{
	"base.json": `{
  "realm": "${name}",
  "enabled": true,
  "displayName": "Realm ${name}",
  "passwordPolicy": "length(${parameters['passwordMinLength']}) and digits(1)",
  "accessTokenLifespan": "${parameters['tokenLifespan']}",
  "clients": [{
    "clientId": "${name}-openid",
    "name": "$${client_openid}",
    "publicClient": false,
    "serviceAccountsEnabled": true,
    "standardFlowEnabled": true,
    "redirectUris": "${parameters['redirectUris']}"
  }, {
    "clientId": "spa",
    "publicClient": true,
    "redirectUris": ["https://spa.example.com/*"]
  }]
}`,
	"empty.json": `{"realm": "${name}", "enabled": true}`,
	"oauth2.json": `{
  "clients": [{"clientId": "oauth2-proxy", "publicClient": false, "serviceAccountsEnabled": true, "standardFlowEnabled": false}],
  "roles": {"realm": [{"name": "support"}], "client": {"oauth2-proxy": [{"name": "viewer"}]}},
  "groups": [{"name": "support", "path": "/support"}],
  "users": [{"username": "service-account-oauth2-proxy", "enabled": true, "serviceAccountClientId": "oauth2-proxy"}]
}`,
	"user.json": `{"users": [{"username": "Agent", "enabled": true}]}`,
}

func TestIntegration(t *testing.T) {
	base := os.Getenv("BUCKETY_KEYCLOAK_TEST_URL")
	if base == "" {
		t.Skip("BUCKETY_KEYCLOAK_TEST_URL is not set")
	}
	t.Setenv("KC_IT_CLIENT_ID", envOr("BUCKETY_KEYCLOAK_TEST_CLIENT_ID", "buckety"))
	t.Setenv("KC_IT_CLIENT_SECRET", os.Getenv("BUCKETY_KEYCLOAK_TEST_CLIENT_SECRET"))
	raw := fmt.Sprintf(`
url: %s
clientId: ${KC_IT_CLIENT_ID}
clientSecret: ${KC_IT_CLIENT_SECRET}
snippets:
  configMap: it
  parameters:
    passwordMinLength: {type: integer, minimum: 8}
    tokenLifespan: {type: integer}
    redirectUris: {type: stringList, pattern: '^https://'}
`, base)
	drv, err := factory(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	d := drv.(*Driver)
	d.UseConfigMapReader(func(context.Context, string) (map[string]string, error) { return integrationSnippets, nil })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	id := make([]byte, 4)
	_, _ = rand.Read(id)
	run := "it-" + hex.EncodeToString(id)
	name, emptyName := run+"-shop", run+"-empty"
	t.Cleanup(func() {
		for _, n := range []string{name, emptyName} {
			_ = d.DeleteBuckety(context.Background(), registry.DeleteRequest{Name: n})
		}
	})
	params := map[string]string{
		"realm": "base.json", "features": "oauth2.json,user.json",
		"passwordMinLength": "12", "tokenLifespan": "600",
		"redirectUris": "https://a.example.com/*,https://b.example.com/*",
	}
	ensure := func(p map[string]string) ([]registry.Change, []string) {
		t.Helper()
		var changes []registry.Change
		var drift []string
		if err := d.EnsureBuckety(ctx, registry.EnsureRequest{
			Name: name, Parameters: p, Namespace: "tenant1", BucketyName: "shop",
			OnChange:       func(c registry.Change) { changes = append(changes, c) },
			OnSnippetDrift: func(dr []string) { drift = dr },
		}); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		return changes, drift
	}

	if insp, err := d.InspectBuckety(ctx, name); err != nil || insp.Exists {
		t.Fatalf("inspect before create: %+v %v", insp, err)
	}
	if ch, _ := ensure(params); len(ch) != 0 {
		t.Errorf("create reported changes %v", ch)
	}
	ch, drift := ensure(params)
	if len(ch) != 0 || len(drift) != 0 {
		t.Fatalf("steady state: changes %v drift %v", ch, drift)
	}
	if insp, err := d.InspectBuckety(ctx, name); err != nil || !insp.Exists || insp.Empty {
		t.Errorf("inspect a realm with clients and a user: %+v %v", insp, err)
	}

	// Both the realm snippets' client and the feature's (imported
	// without a secret) work with the secret the access gets.
	for _, cid := range []string{"${name}-openid", "oauth2-proxy"} {
		res, err := d.GrantAccess(ctx, registry.GrantRequest{
			BucketyName: name, BucketyNamespace: "tenant1", BucketyParameters: params,
			Role: "Reader", Parameters: map[string]string{"clientId": cid},
		})
		if err != nil {
			t.Fatalf("grant %s: %v", cid, err)
		}
		if got := string(res.SecretData["issuer"]); got != base+"/realms/"+name {
			t.Errorf("issuer %q", got)
		}
		clientCredentials(t, ctx, res.SecretData)
	}
	if _, err := d.GrantAccess(ctx, registry.GrantRequest{
		BucketyName: name, BucketyNamespace: "tenant1", BucketyParameters: params,
		Role: "Reader", Parameters: map[string]string{"clientId": "spa"},
	}); err == nil || !strings.Contains(err.Error(), "not confidential") {
		t.Errorf("public client: %v", err)
	}

	// Out of band: a feature's client deleted and a realm setting
	// changed, with the controller's own credentials (it holds the
	// realm's admin roles as its creator).
	var clients []struct {
		ID string `json:"id"`
	}
	if err := d.conn.do(ctx, http.MethodGet, realmPath(name)+"/clients?clientId=oauth2-proxy", nil, &clients); err != nil || len(clients) != 1 {
		t.Fatalf("look up oauth2-proxy: %v %v", clients, err)
	}
	if err := d.conn.do(ctx, http.MethodDelete, realmPath(name)+"/clients/"+url.PathEscape(clients[0].ID), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.conn.do(ctx, http.MethodPut, realmPath(name), map[string]any{"displayName": "Changed by hand"}, nil); err != nil {
		t.Fatal(err)
	}
	ch, drift = ensure(params)
	if len(ch) != 1 || ch[0].Reason != ReasonFeatureImported || !strings.HasPrefix(ch[0].New, "oauth2.json (client oauth2-proxy") {
		t.Errorf("restoring a deleted client: %+v", ch)
	}
	if len(drift) != 1 || !strings.HasPrefix(drift[0], `displayName: realm "Changed by hand"`) {
		t.Errorf("drift %q", drift)
	}
	if ch, _ := ensure(params); len(ch) != 0 {
		t.Errorf("after the restore: %v", ch)
	}

	// An empty realm by decision 3: built-in clients only.
	if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: emptyName, Parameters: map[string]string{"realm": "empty.json"}}); err != nil {
		t.Fatal(err)
	}
	if insp, err := d.InspectBuckety(ctx, emptyName); err != nil || !insp.Exists || !insp.Empty {
		t.Errorf("inspect an empty realm: %+v %v", insp, err)
	}

	for _, n := range []string{name, emptyName} {
		if err := d.DeleteBuckety(ctx, registry.DeleteRequest{Name: n}); err != nil {
			t.Fatal(err)
		}
		if insp, err := d.InspectBuckety(ctx, n); err != nil || insp.Exists {
			t.Errorf("after delete: %+v %v", insp, err)
		}
	}
	// The controller may not read the master realm's content.
	if _, err := d.realmEmpty(ctx, "master"); err == nil {
		t.Log("note: the controller's client can read the master realm; it should hold create-realm only")
	}
}

// clientCredentials gets a token with the Secret's client, as a
// workload would.
func clientCredentials(t *testing.T, ctx context.Context, data map[string][]byte) {
	t.Helper()
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {string(data["clientId"])},
		"client_secret": {string(data["clientSecret"])},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, string(data["issuer"])+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Errorf("client credentials for %s: %s %s", data["clientId"], resp.Status, errorMessage(body))
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
