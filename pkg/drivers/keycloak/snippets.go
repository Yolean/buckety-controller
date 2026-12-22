package keycloak

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/snippet"
)

// snippetsTTL is how long the snippets ConfigMap is used before it
// is read again.
const snippetsTTL = time.Minute

// The driver's own Buckety parameters.
const (
	paramRealm    = "realm"
	paramFeatures = "features"
)

var ownParameters = []string{paramRealm, paramFeatures}

// featureKeys are the top-level keys partial import covers, which
// feature snippets may hold.
var featureKeys = []string{"users", "groups", "clients", "roles", "identityProviders"}

// configMapKeyRE is a ConfigMap data key.
var configMapKeyRE = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// parseList splits a comma-separated list of ConfigMap keys: no
// whitespace, no empty entries, no duplicates.
func parseList(param, value string) ([]string, error) {
	if value == "" {
		return nil, fmt.Errorf("parameters.%s is empty; list one or more snippet keys, comma-separated", param)
	}
	items := strings.Split(value, ",")
	seen := make(map[string]bool, len(items))
	for _, k := range items {
		switch {
		case k == "":
			return nil, fmt.Errorf("parameters.%s %q has an empty entry", param, value)
		case !configMapKeyRE.MatchString(k) || len(k) > 253:
			return nil, fmt.Errorf("parameters.%s: %q is not a ConfigMap key (letters, digits, '-', '_' and '.', no spaces)", param, k)
		case seen[k]:
			return nil, fmt.Errorf("parameters.%s lists %q twice", param, k)
		}
		seen[k] = true
	}
	return items, nil
}

// snippetCache holds the snippets ConfigMap as last read.
type snippetCache struct {
	mu      sync.Mutex
	read    registry.ConfigMapReader
	data    map[string]string
	err     error
	fetched time.Time
}

// snippets returns the snippets ConfigMap's data, read at most
// snippetsTTL ago.
func (d *Driver) snippets(ctx context.Context) (map[string]string, error) {
	c := &d.snippetCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := d.conn.clock()
	if now.Sub(c.fetched) < snippetsTTL && (c.data != nil || c.err != nil) {
		return c.data, c.err
	}
	name := d.cfg.Snippets.ConfigMap
	if c.read == nil {
		return nil, &registry.ErrSnippet{Err: fmt.Errorf("ConfigMap %s: no ConfigMap reader is wired to the driver", name)}
	}
	data, err := c.read(ctx, name)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		c.fetched, c.data, c.err = now, nil, &registry.ErrSnippet{Err: fmt.Errorf("read ConfigMap %s: %w", name, err)}
		return nil, c.err
	}
	if data == nil {
		data = map[string]string{}
	}
	c.fetched, c.data, c.err = now, data, nil
	return data, nil
}

// vars are the snippet variables of a Buckety.
func (d *Driver) vars(name, namespace string, params map[string]string) snippet.Vars {
	return snippet.Vars{
		Name:       name,
		Namespace:  namespace,
		Backend:    d.backendDefaults,
		Parameters: params,
		Declared:   d.cfg.Snippets.Parameters,
	}
}

// snippetErr wraps a rendering error with the ConfigMap and key.
func (d *Driver) snippetErr(key string, err error) error {
	return &registry.ErrSnippet{Err: fmt.Errorf("%s/%s: %w", d.cfg.Snippets.ConfigMap, key, err)}
}

// renderObject parses and renders one snippet, which must be a JSON
// object.
func (d *Driver) renderObject(data map[string]string, key string, v snippet.Vars) (map[string]any, error) {
	raw, ok := data[key]
	if !ok {
		return nil, d.snippetErr(key, errors.New("no such key in the ConfigMap"))
	}
	doc, err := snippet.Parse([]byte(raw))
	if err != nil {
		return nil, d.snippetErr(key, err)
	}
	if _, ok := doc.(map[string]any); !ok {
		return nil, d.snippetErr(key, errors.New("a snippet must be a JSON object"))
	}
	out, err := snippet.Render(doc, v)
	if err != nil {
		return nil, d.snippetErr(key, err)
	}
	return out.(map[string]any), nil
}

// rendered is what a Buckety's snippets make: the merged realm
// representation and each feature's partial import request.
type rendered struct {
	realm    map[string]any
	features []feature
}

type feature struct {
	key     string
	request map[string]any
}

// render reads, renders and checks the snippets the Buckety's
// parameters select. Every error is an ErrSnippet, except the
// caller's own cancellation.
func (d *Driver) render(ctx context.Context, name, namespace string, params map[string]string) (*rendered, error) {
	realmKeys, err := parseList(paramRealm, params[paramRealm])
	if _, ok := params[paramRealm]; !ok {
		return nil, &registry.ErrSnippet{Err: fmt.Errorf("parameters.%s is required: the realm snippets to create the realm from", paramRealm)}
	}
	if err != nil {
		return nil, &registry.ErrSnippet{Err: err}
	}
	var featureKeysList []string
	if v, ok := params[paramFeatures]; ok {
		if featureKeysList, err = parseList(paramFeatures, v); err != nil {
			return nil, &registry.ErrSnippet{Err: err}
		}
	}
	data, err := d.snippets(ctx)
	if err != nil {
		return nil, err
	}
	v := d.vars(name, namespace, params)
	out := &rendered{realm: map[string]any{}}
	for _, k := range realmKeys {
		obj, err := d.renderObject(data, k, v)
		if err != nil {
			return nil, err
		}
		snippet.MergeTopLevel(out.realm, obj)
	}
	if r, ok := out.realm["realm"]; ok && r != name {
		return nil, &registry.ErrSnippet{Err: fmt.Errorf("the realm snippets %s set \"realm\" to %v, but the realm is %q; write \"realm\": \"${name}\" or leave it out",
			strings.Join(realmKeys, ","), r, name)}
	}
	out.realm["realm"] = name
	for _, k := range featureKeysList {
		obj, err := d.renderObject(data, k, v)
		if err != nil {
			return nil, err
		}
		for top := range obj {
			if !slices.Contains(featureKeys, top) {
				return nil, d.snippetErr(k, fmt.Errorf("a feature snippet is a partial import request with keys among %s; %q is not one (the driver sets ifResourceExists itself; realm settings belong in realm snippets)",
					strings.Join(featureKeys, ", "), top))
			}
		}
		obj["ifResourceExists"] = "SKIP"
		out.features = append(out.features, feature{key: k, request: obj})
	}
	return out, nil
}

// definedClient reports whether the rendered snippets define a
// client with clientId.
func (r *rendered) definedClient(clientID string) bool {
	if hasClient(r.realm["clients"], clientID) {
		return true
	}
	for _, f := range r.features {
		if hasClient(f.request["clients"], clientID) {
			return true
		}
	}
	return false
}

func hasClient(clients any, clientID string) bool {
	list, _ := clients.([]any)
	for _, c := range list {
		if m, ok := c.(map[string]any); ok && m["clientId"] == clientID {
			return true
		}
	}
	return false
}
