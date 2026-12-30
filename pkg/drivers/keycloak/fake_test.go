package keycloak

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeKeycloak is the part of Keycloak's admin API the driver uses,
// in memory: realms with clients, groups, realm and client roles,
// identity providers, users and user federation components.
type fakeKeycloak struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	realms  map[string]*fakeRealm
	calls   []string // "METHOD path" of every admin call
	tokens  int
	ids     int
	forbid  map[string]bool // realm names the controller may not read
	hidden  map[string]bool // realms whose next GET answers 404
	created []map[string]any
}

type fakeRealm struct {
	rep        map[string]any
	clients    []map[string]any // with "id" and "secret"
	groups     []string
	realmRoles []string
	clientRole map[string][]string // client id -> roles
	idps       []string
	users      []string
	emails     map[string]string // username -> email
	federation int
}

const fakeClientID, fakeClientSecret = "buckety", "s3cr3t"

func newFakeKeycloak(t *testing.T) *fakeKeycloak {
	f := &fakeKeycloak{t: t, realms: map[string]*fakeRealm{}, forbid: map[string]bool{}, hidden: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKeycloak) nextID() string {
	f.ids++
	return fmt.Sprintf("id-%d", f.ids)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeKeycloak) builtinRealm(name string, rep map[string]any) *fakeRealm {
	r := &fakeRealm{rep: map[string]any{}, clientRole: map[string][]string{}}
	for k, v := range rep {
		switch k {
		case "clients", "groups", "roles", "users", "identityProviders":
		default:
			r.rep[k] = v
		}
	}
	r.rep["id"] = name
	if _, ok := r.rep["enabled"]; !ok {
		r.rep["enabled"] = false
	}
	r.rep["sslRequired"] = "external"
	for _, b := range builtinClients {
		r.clients = append(r.clients, map[string]any{"id": f.nextID(), "clientId": b, "publicClient": true})
	}
	r.realmRoles = []string{"offline_access", "uma_authorization", "default-roles-" + name}
	f.importInto(r, rep)
	return r
}

// importInto adds what req defines and r lacks (SKIP semantics).
func (f *fakeKeycloak) importInto(r *fakeRealm, req map[string]any) {
	for _, c := range objects(req["clients"]) {
		cid := c["clientId"].(string)
		if r.client(cid) != nil {
			continue
		}
		nc := map[string]any{"id": f.nextID(), "clientId": cid, "publicClient": c["publicClient"] == true, "bearerOnly": c["bearerOnly"] == true}
		nc["secret"] = "generated-" + cid + "-" + f.nextID()
		r.clients = append(r.clients, nc)
	}
	for _, g := range objects(req["groups"]) {
		name := g["name"].(string)
		if !contains(r.groups, name) {
			r.groups = append(r.groups, name)
		}
	}
	if roles, ok := req["roles"].(map[string]any); ok {
		for _, x := range objects(roles["realm"]) {
			if n := x["name"].(string); !contains(r.realmRoles, n) {
				r.realmRoles = append(r.realmRoles, n)
			}
		}
		if bc, ok := roles["client"].(map[string]any); ok {
			for cid, list := range bc {
				c := r.client(cid)
				if c == nil {
					continue
				}
				id := c["id"].(string)
				for _, x := range objects(list) {
					if n := x["name"].(string); !contains(r.clientRole[id], n) {
						r.clientRole[id] = append(r.clientRole[id], n)
					}
				}
			}
		}
	}
	for _, i := range objects(req["identityProviders"]) {
		if a := i["alias"].(string); !contains(r.idps, a) {
			r.idps = append(r.idps, a)
		}
	}
	for _, u := range objects(req["users"]) {
		if n := strings.ToLower(u["username"].(string)); !contains(r.users, n) {
			r.users = append(r.users, n)
			if e, ok := u["email"].(string); ok {
				if r.emails == nil {
					r.emails = map[string]string{}
				}
				r.emails[n] = e
			}
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (r *fakeRealm) client(cid string) map[string]any {
	for _, c := range r.clients {
		if c["clientId"] == cid {
			return c
		}
	}
	return nil
}

func (r *fakeRealm) clientByID(id string) map[string]any {
	for _, c := range r.clients {
		if c["id"] == id {
			return c
		}
	}
	return nil
}

func (f *fakeKeycloak) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := req.URL.EscapedPath()
	if path == "/realms/master/protocol/openid-connect/token" {
		_ = req.ParseForm()
		if req.Form.Get("client_id") != fakeClientID || req.Form.Get("client_secret") != fakeClientSecret {
			writeJSON(w, 401, map[string]string{"error": "unauthorized_client", "error_description": "Invalid client or Invalid client credentials"})
			return
		}
		f.tokens++
		writeJSON(w, 200, map[string]any{"access_token": "tok", "expires_in": 300})
		return
	}
	if strings.HasPrefix(path, "/realms/") && strings.HasSuffix(path, "/.well-known/openid-configuration") {
		name, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(path, "/realms/"), "/.well-known/openid-configuration"))
		if f.realms[name] == nil {
			writeJSON(w, 404, map[string]string{"error": "Realm does not exist"})
			return
		}
		writeJSON(w, 200, map[string]string{"issuer": "http://kc.internal/realms/" + name})
		return
	}
	if req.Header.Get("Authorization") != "Bearer tok" {
		writeJSON(w, 401, map[string]string{"error": "HTTP 401 Unauthorized"})
		return
	}
	f.calls = append(f.calls, req.Method+" "+req.URL.RequestURI())
	rest, ok := strings.CutPrefix(path, "/admin/realms")
	if !ok {
		writeJSON(w, 404, nil)
		return
	}
	if rest == "" {
		if req.Method != http.MethodPost {
			writeJSON(w, 405, nil)
			return
		}
		var rep map[string]any
		_ = json.NewDecoder(req.Body).Decode(&rep)
		name := rep["realm"].(string)
		if f.realms[name] != nil {
			writeJSON(w, 409, map[string]string{"errorMessage": "Conflict detected. See logs for details"})
			return
		}
		f.created = append(f.created, rep)
		f.realms[name] = f.builtinRealm(name, rep)
		w.WriteHeader(201)
		return
	}
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	name, _ := url.PathUnescape(parts[0])
	if f.forbid[name] {
		writeJSON(w, 403, map[string]string{"error": "HTTP 403 Forbidden"})
		return
	}
	r := f.realms[name]
	if f.hidden[name] && len(parts) == 1 && req.Method == http.MethodGet {
		delete(f.hidden, name)
		r = nil
	}
	if r == nil {
		writeJSON(w, 404, map[string]string{"error": "Realm not found."})
		return
	}
	sub := parts[1:]
	q := req.URL.Query()
	switch {
	case len(sub) == 0 && req.Method == http.MethodGet:
		writeJSON(w, 200, r.rep)
	case len(sub) == 0 && req.Method == http.MethodDelete:
		delete(f.realms, name)
		w.WriteHeader(204)
	case len(sub) == 1 && sub[0] == "partialImport":
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body["ifResourceExists"] != "SKIP" {
			writeJSON(w, 400, map[string]string{"errorMessage": "expected SKIP"})
			return
		}
		f.importInto(r, body)
		writeJSON(w, 200, map[string]any{"added": 1})
	case len(sub) == 2 && sub[0] == "users" && sub[1] == "count":
		writeJSON(w, 200, len(r.users))
	case len(sub) == 1 && sub[0] == "users":
		var out []map[string]any
		for _, u := range r.users {
			if u == q.Get("username") {
				if r.rep["registrationEmailAsUsername"] == true && r.emails[u] != "" {
					u = r.emails[u]
				}
				out = append(out, map[string]any{"username": u})
			}
		}
		writeJSON(w, 200, out)
	case len(sub) == 2 && sub[0] == "identity-provider" && sub[1] == "instances":
		var out []map[string]any
		for _, a := range r.idps {
			out = append(out, map[string]any{"alias": a})
		}
		writeJSON(w, 200, out)
	case len(sub) == 3 && sub[0] == "identity-provider":
		a, _ := url.PathUnescape(sub[2])
		if !contains(r.idps, a) {
			writeJSON(w, 404, nil)
			return
		}
		writeJSON(w, 200, map[string]any{"alias": a})
	case len(sub) == 1 && sub[0] == "components":
		out := []map[string]any{}
		for i := 0; i < r.federation; i++ {
			out = append(out, map[string]any{"providerType": q.Get("type")})
		}
		writeJSON(w, 200, out)
	case len(sub) == 2 && sub[0] == "group-by-path":
		g, _ := url.PathUnescape(sub[1])
		if !contains(r.groups, g) {
			writeJSON(w, 404, nil)
			return
		}
		writeJSON(w, 200, map[string]any{"name": g})
	case len(sub) == 2 && sub[0] == "roles":
		n, _ := url.PathUnescape(sub[1])
		if !contains(r.realmRoles, n) {
			writeJSON(w, 404, nil)
			return
		}
		writeJSON(w, 200, map[string]any{"name": n})
	case len(sub) == 1 && sub[0] == "clients":
		out := []map[string]any{}
		for _, c := range r.clients {
			if cid := q.Get("clientId"); cid == "" || c["clientId"] == cid {
				out = append(out, map[string]any{"id": c["id"], "clientId": c["clientId"], "publicClient": c["publicClient"], "bearerOnly": c["bearerOnly"]})
			}
		}
		writeJSON(w, 200, out)
	case len(sub) == 3 && sub[0] == "clients" && sub[2] == "client-secret":
		c := r.clientByID(sub[1])
		if c == nil {
			writeJSON(w, 404, nil)
			return
		}
		writeJSON(w, 200, map[string]any{"type": "secret", "value": c["secret"]})
	case len(sub) == 4 && sub[0] == "clients" && sub[2] == "roles":
		n, _ := url.PathUnescape(sub[3])
		if !contains(r.clientRole[sub[1]], n) {
			writeJSON(w, 404, nil)
			return
		}
		writeJSON(w, 200, map[string]any{"name": n})
	default:
		f.t.Errorf("fake keycloak: unhandled %s %s", req.Method, req.URL.RequestURI())
		writeJSON(w, 500, nil)
	}
}

// writes returns the calls that changed something.
func (f *fakeKeycloak) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeKeycloak) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}
