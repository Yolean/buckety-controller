// Package keycloak is the Keycloak driver: a Buckety is a realm,
// created from JSON snippets the platform provides and completed by
// partial import of feature snippets; a BucketyAccess reads the
// secret of a confidential client the snippets define.
//
// docs/keycloak.md is the design, with the decisions taken. In
// short: realm snippets apply when the realm is created; feature
// snippets add what is missing on every pass and never change what
// exists; differences between a realm and its realm snippets are
// reported as the SnippetDrift condition, not fixed. Snippets come
// from one ConfigMap per backend in the controller's namespace, read
// through the API server and cached for a minute.
package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// DriverName matches backends[].driver in buckety-controller.yaml.
const DriverName = "keycloak"

// version is the driver SemVer. Injected at build time via
//
//	-ldflags '-X github.com/Yolean/buckety-controller/pkg/drivers/keycloak.version=0.1.0'
//
// per SPEC Driver versioning. Default keeps tests building.
var version = "0.1.0"

// ReasonFeatureImported is the registry.Change reason for a feature
// snippet imported into a realm that existed before the pass.
const ReasonFeatureImported = "FeatureImported"

func init() {
	registry.Register(DriverName, version, factory)
}

func factory(raw json.RawMessage) (registry.Driver, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	return newDriver(cfg), nil
}

// newDriver connects lazily: a Keycloak that is down at controller
// start fails reconciles, not startup.
func newDriver(cfg *Config) *Driver {
	return &Driver{cfg: cfg, conn: &conn{cfg: cfg}}
}

// Driver implements registry.Driver for Keycloak.
type Driver struct {
	cfg             *Config
	conn            *conn
	snippetCache    snippetCache
	backendDefaults map[string]string
}

func (d *Driver) Name() string    { return DriverName }
func (d *Driver) Version() string { return version }

// UseSecretReader receives the controller's uncached Secret reader
// (registry.UseSecretReader), through which caSecret is read.
func (d *Driver) UseSecretReader(r registry.SecretReader) {
	d.conn.caMu.Lock()
	defer d.conn.caMu.Unlock()
	d.conn.readCA = r
}

// UseConfigMapReader receives the reader of ConfigMaps in the
// controller's namespace (registry.UseConfigMapReader), through which
// the snippets are read.
func (d *Driver) UseConfigMapReader(r registry.ConfigMapReader) {
	d.snippetCache.mu.Lock()
	defer d.snippetCache.mu.Unlock()
	d.snippetCache.read = r
}

// UseBackendDefaults receives the backend entry's defaults map, which
// ${backend.X} in snippets resolves against.
func (d *Driver) UseBackendDefaults(defaults map[string]string) {
	d.backendDefaults = defaults
}

// RequiredParameters (registry.CheckRequiredParameters): a realm is
// made from realm snippets, so realm must be set, in spec.parameters
// or as a backend parameter default.
func (d *Driver) RequiredParameters() []string { return []string{paramRealm} }

// realmNameRE is a realm name the driver manages.
var realmNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

func checkRealm(name string) error {
	if name == "master" {
		return fmt.Errorf("realm %q is Keycloak's administration realm and is never managed by the controller", name)
	}
	if !realmNameRE.MatchString(name) {
		return fmt.Errorf("realm name %q must be letters, digits, '-', '_' and '.', starting with a letter or digit, at most 255 characters", name)
	}
	return nil
}

func realmPath(name string) string { return "/admin/realms/" + url.PathEscape(name) }

// getRealm returns the realm's representation, nil when it does not
// exist. A realm the controller may not read is reported through
// errForbidden.
func (d *Driver) getRealm(ctx context.Context, name string) (map[string]any, error) {
	var rep map[string]any
	err := d.conn.do(ctx, http.MethodGet, realmPath(name), nil, &rep)
	switch {
	case err == nil:
		return rep, nil
	case isStatus(err, http.StatusNotFound):
		return nil, nil
	}
	return nil, err
}

// builtinClients are the clients Keycloak creates in every realm.
var builtinClients = []string{"account", "account-console", "admin-cli", "broker", "realm-management", "security-admin-console"}

// userStorageProvider is the component type of user federation.
const userStorageProvider = "org.keycloak.storage.UserStorageProvider"

// InspectBuckety reports whether the realm exists, and whether it is
// empty: no users, no identity providers, no user federation and no
// clients beyond Keycloak's built-in ones. A realm the controller's
// account may not read (403) exists and is reported non-empty.
func (d *Driver) InspectBuckety(ctx context.Context, name string) (registry.Inspection, error) {
	if err := checkRealm(name); err != nil {
		return registry.Inspection{}, fmt.Errorf("keycloak: %w", err)
	}
	rep, err := d.getRealm(ctx, name)
	if isStatus(err, http.StatusForbidden) {
		return registry.Inspection{Exists: true}, nil
	}
	if err != nil {
		return registry.Inspection{}, fmt.Errorf("keycloak: look up realm %q: %w", name, err)
	}
	if rep == nil {
		return registry.Inspection{}, nil
	}
	empty, err := d.realmEmpty(ctx, name)
	if isStatus(err, http.StatusForbidden) {
		return registry.Inspection{Exists: true}, nil
	}
	if err != nil {
		return registry.Inspection{}, fmt.Errorf("keycloak: inspect realm %q: %w", name, err)
	}
	return registry.Inspection{Exists: true, Empty: empty}, nil
}

func (d *Driver) realmEmpty(ctx context.Context, name string) (bool, error) {
	p := realmPath(name)
	var users json.Number
	if err := d.conn.do(ctx, http.MethodGet, p+"/users/count", nil, &users); err != nil {
		return false, err
	}
	if users.String() != "0" {
		return false, nil
	}
	var idps []map[string]any
	if err := d.conn.do(ctx, http.MethodGet, p+"/identity-provider/instances", nil, &idps); err != nil {
		return false, err
	}
	if len(idps) > 0 {
		return false, nil
	}
	var federation []map[string]any
	if err := d.conn.do(ctx, http.MethodGet, p+"/components?type="+url.QueryEscape(userStorageProvider), nil, &federation); err != nil {
		return false, err
	}
	if len(federation) > 0 {
		return false, nil
	}
	var clients []struct {
		ClientID string `json:"clientId"`
	}
	if err := d.conn.do(ctx, http.MethodGet, p+"/clients", nil, &clients); err != nil {
		return false, err
	}
	for _, c := range clients {
		if !slices.Contains(builtinClients, c.ClientID) {
			return false, nil
		}
	}
	return true, nil
}

// EnsureBuckety creates the realm from its realm snippets and imports
// its features when the realm is missing. For a realm that exists it
// imports each feature that defines something the realm lacks, and
// reports how the realm differs from its realm snippets today
// (OnSnippetDrift). Nothing that exists is changed.
func (d *Driver) EnsureBuckety(ctx context.Context, req registry.EnsureRequest) error {
	name := req.Name
	if err := checkRealm(name); err != nil {
		return fmt.Errorf("keycloak: %w", err)
	}
	if err := d.ValidateParameters(req.Parameters); err != nil {
		return fmt.Errorf("keycloak: %w", err)
	}
	r, err := d.render(ctx, name, req.Namespace, req.Parameters)
	if err != nil {
		return err
	}
	existing, err := d.getRealm(ctx, name)
	if err != nil {
		return fmt.Errorf("keycloak: look up realm %q: %w", name, err)
	}
	if existing == nil {
		err := d.conn.do(ctx, http.MethodPost, "/admin/realms", r.realm, nil)
		switch {
		case err == nil:
			for _, f := range r.features {
				if err := d.importFeature(ctx, name, f); err != nil {
					return err
				}
			}
			if req.OnSnippetDrift != nil {
				req.OnSnippetDrift(nil)
			}
			return nil
		case isStatus(err, http.StatusConflict):
			// Made between the lookup and the create: it exists.
			if existing, err = d.getRealm(ctx, name); err != nil {
				return fmt.Errorf("keycloak: look up realm %q: %w", name, err)
			}
			if existing == nil {
				return fmt.Errorf("keycloak: create realm %q: Keycloak answered conflict, but the realm is not there", name)
			}
		default:
			return fmt.Errorf("keycloak: create realm %q: %w", name, err)
		}
	}
	for _, f := range r.features {
		missing, err := d.missing(ctx, name, f.request)
		if err != nil {
			return fmt.Errorf("keycloak: realm %q feature %s: %w", name, f.key, err)
		}
		if len(missing) == 0 {
			continue
		}
		if err := d.importFeature(ctx, name, f); err != nil {
			return err
		}
		featuresImported.WithLabelValues(req.Namespace, req.BucketyName, name).Inc()
		if req.OnChange != nil {
			req.OnChange(registry.Change{
				Reason:    ReasonFeatureImported,
				Parameter: paramFeatures,
				New:       fmt.Sprintf("%s (%s)", f.key, strings.Join(missing, ", ")),
			})
		}
	}
	if req.OnSnippetDrift != nil {
		req.OnSnippetDrift(drift(r.realm, existing))
	}
	return nil
}

func (d *Driver) importFeature(ctx context.Context, realm string, f feature) error {
	if err := d.conn.do(ctx, http.MethodPost, realmPath(realm)+"/partialImport", f.request, nil); err != nil {
		return fmt.Errorf("keycloak: realm %q: import feature %s: %w", realm, f.key, err)
	}
	return nil
}

// missing lists what a feature defines that the realm lacks, as
// "<kind> <name>": clients by clientId, groups by name, realm and
// client roles by name, identity providers by alias, users by
// username.
func (d *Driver) missing(ctx context.Context, realm string, req map[string]any) ([]string, error) {
	p := realmPath(realm)
	var out []string
	clientIDs := map[string]string{}
	clientID := func(cid string) (string, error) {
		if id, ok := clientIDs[cid]; ok {
			return id, nil
		}
		var list []struct {
			ID       string `json:"id"`
			ClientID string `json:"clientId"`
		}
		if err := d.conn.do(ctx, http.MethodGet, p+"/clients?clientId="+url.QueryEscape(cid), nil, &list); err != nil {
			return "", err
		}
		id := ""
		for _, c := range list {
			if c.ClientID == cid {
				id = c.ID
			}
		}
		clientIDs[cid] = id
		return id, nil
	}
	exists := func(path string) (bool, error) {
		err := d.conn.do(ctx, http.MethodGet, path, nil, nil)
		if isStatus(err, http.StatusNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	for _, c := range objects(req["clients"]) {
		cid, _ := c["clientId"].(string)
		id, err := clientID(cid)
		if err != nil {
			return nil, err
		}
		if id == "" {
			out = append(out, "client "+cid)
		}
	}
	for _, g := range objects(req["groups"]) {
		name, _ := g["name"].(string)
		ok, err := exists(p + "/group-by-path/" + url.PathEscape(name))
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, "group "+name)
		}
	}
	if roles, ok := req["roles"].(map[string]any); ok {
		for _, r := range objects(roles["realm"]) {
			name, _ := r["name"].(string)
			ok, err := exists(p + "/roles/" + url.PathEscape(name))
			if err != nil {
				return nil, err
			}
			if !ok {
				out = append(out, "realm role "+name)
			}
		}
		if byClient, ok := roles["client"].(map[string]any); ok {
			cids := make([]string, 0, len(byClient))
			for cid := range byClient {
				cids = append(cids, cid)
			}
			sort.Strings(cids)
			for _, cid := range cids {
				id, err := clientID(cid)
				if err != nil {
					return nil, err
				}
				for _, r := range objects(byClient[cid]) {
					name, _ := r["name"].(string)
					found := false
					if id != "" {
						if found, err = exists(p + "/clients/" + url.PathEscape(id) + "/roles/" + url.PathEscape(name)); err != nil {
							return nil, err
						}
					}
					if !found {
						out = append(out, "client role "+cid+"/"+name)
					}
				}
			}
		}
	}
	for _, i := range objects(req["identityProviders"]) {
		alias, _ := i["alias"].(string)
		ok, err := exists(p + "/identity-provider/instances/" + url.PathEscape(alias))
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, "identity provider "+alias)
		}
	}
	for _, u := range objects(req["users"]) {
		username, _ := u["username"].(string)
		var list []struct {
			Username string `json:"username"`
		}
		q := "?exact=true&briefRepresentation=true&username=" + url.QueryEscape(strings.ToLower(username))
		if err := d.conn.do(ctx, http.MethodGet, p+"/users"+q, nil, &list); err != nil {
			return nil, err
		}
		found := false
		for _, l := range list {
			if strings.EqualFold(l.Username, username) {
				found = true
			}
		}
		if !found {
			out = append(out, "user "+username)
		}
	}
	return out, nil
}

func objects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// drift compares every top-level key of the rendered realm whose
// value is a string, number or boolean with the realm's
// representation. Nested objects and arrays are not compared:
// Keycloak fills in defaults and reorders them.
func drift(want, have map[string]any) []string {
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		w := want[k]
		switch w.(type) {
		case string, json.Number, bool:
		default:
			continue
		}
		h, ok := have[k]
		if !ok {
			out = append(out, fmt.Sprintf("%s: realm has none, snippets %s", k, show(w)))
			continue
		}
		if !sameScalar(w, h) {
			out = append(out, fmt.Sprintf("%s: realm %s, snippets %s", k, show(h), show(w)))
		}
	}
	return out
}

func sameScalar(a, b any) bool {
	an, aNum := a.(json.Number)
	bn, bNum := b.(json.Number)
	if aNum && bNum {
		af, _, aerr := big.ParseFloat(an.String(), 10, 256, big.ToNearestEven)
		bf, _, berr := big.ParseFloat(bn.String(), 10, 256, big.ToNearestEven)
		if aerr == nil && berr == nil {
			return af.Cmp(bf) == 0
		}
		return an == bn
	}
	return a == b
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// DeleteBuckety deletes the realm with its users, clients and
// sessions. Idempotent; one call, so there is no in-progress state.
func (d *Driver) DeleteBuckety(ctx context.Context, req registry.DeleteRequest) error {
	if err := checkRealm(req.Name); err != nil {
		return fmt.Errorf("keycloak: %w", err)
	}
	err := d.conn.do(ctx, http.MethodDelete, realmPath(req.Name), nil, nil)
	if err != nil && !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("keycloak: delete realm %q: %w", req.Name, err)
	}
	return nil
}

// ValidateParameters accepts realm and features, lists of snippet
// keys, and the parameters the backend declares, each checked
// against its declaration.
func (d *Driver) ValidateParameters(params map[string]string) error {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := params[k]
		switch k {
		case paramRealm, paramFeatures:
			if _, err := parseList(k, v); err != nil {
				return err
			}
		default:
			if _, ok := d.cfg.Snippets.Parameters[k]; !ok {
				return fmt.Errorf("unknown parameter %q (keycloak accepts realm, features and the parameters the backend declares in snippets.parameters: %s)", k, d.declaredList())
			}
			if err := d.cfg.Snippets.Parameters.Validate(k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Driver) declaredList() string {
	if len(d.cfg.Snippets.Parameters) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(d.cfg.Snippets.Parameters))
	for k := range d.cfg.Snippets.Parameters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// ValidateUpdateParameters accepts every valid change: none is
// refused, since realm snippets apply at creation only and features
// only add. UpdateWarnings says so on the apply.
func (d *Driver) ValidateUpdateParameters(oldParams, newParams map[string]string) error {
	return d.ValidateParameters(newParams)
}

// UpdateWarnings (registry.UpdateWarnings) names the accepted changes
// that an existing realm does not follow.
func (d *Driver) UpdateWarnings(oldParams, newParams map[string]string) []string {
	var out []string
	if oldParams[paramRealm] != newParams[paramRealm] {
		out = append(out, "parameters.realm changed: realm snippets apply when the realm is created; an existing realm is not changed, and the SnippetDrift condition shows where it differs")
	}
	var changed []string
	for k := range d.cfg.Snippets.Parameters {
		o, ook := oldParams[k]
		n, nok := newParams[k]
		if o != n || ook != nok {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	if len(changed) > 0 {
		out = append(out, fmt.Sprintf("parameters %s changed: an existing realm keeps what its snippets made at creation, and features already imported are not changed; features imported from now on use the new values", strings.Join(changed, ", ")))
	}
	oldF, _ := parseList(paramFeatures, oldParams[paramFeatures])
	newF, _ := parseList(paramFeatures, newParams[paramFeatures])
	var removed []string
	for _, f := range oldF {
		if !slices.Contains(newF, f) {
			removed = append(removed, f)
		}
	}
	if len(removed) > 0 {
		out = append(out, fmt.Sprintf("parameters.features no longer lists %s: removing a feature removes nothing from the realm", strings.Join(removed, ", ")))
	}
	return out
}

// ValidateResourceName accepts realm names: letters, digits, '-',
// '_' and '.', starting with a letter or digit, at most 255
// characters, and not master.
func (d *Driver) ValidateResourceName(name string) error {
	return checkRealm(name)
}

var errNoSelector = errors.New("keycloak grants one realm per access; bucketySelector is not supported")
