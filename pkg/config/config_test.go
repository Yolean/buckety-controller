package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

func TestEffectiveParameters(t *testing.T) {
	b := Backend{Parameters: map[string]string{
		"location":   "EUROPE-WEST4",
		"versioning": "false",
	}}
	// CR wins per key; backend fills the rest.
	got := b.EffectiveParameters(map[string]string{"versioning": "true", "lifecycle": "{}"})
	if got["location"] != "EUROPE-WEST4" || got["versioning"] != "true" || got["lifecycle"] != "{}" {
		t.Errorf("merged: %v", got)
	}
	// No backend defaults: CR map passes through untouched.
	if out := (Backend{}).EffectiveParameters(map[string]string{"a": "1"}); out["a"] != "1" || len(out) != 1 {
		t.Errorf("passthrough: %v", out)
	}
	// Nil CR params with backend defaults still yields defaults.
	if out := b.EffectiveParameters(nil); out["location"] != "EUROPE-WEST4" {
		t.Errorf("defaults only: %v", out)
	}
}

// stubDriver is a minimal registry.Driver for exercising the
// config layer; templated declares TemplatedParameters, and
// ValidateParameters rejects any declared-templated key it is
// handed, proving Load stripped them before validating backend
// parameter defaults.
type stubDriver struct{ templated []string }

func (s stubDriver) Name() string    { return "stub" }
func (s stubDriver) Version() string { return "0.0.1" }
func (s stubDriver) InspectBuckety(context.Context, string) (registry.Inspection, error) {
	return registry.Inspection{}, nil
}
func (s stubDriver) EnsureBuckety(context.Context, registry.EnsureRequest) error { return nil }
func (s stubDriver) DeleteBuckety(context.Context, registry.DeleteRequest) error { return nil }
func (s stubDriver) GrantAccess(context.Context, registry.GrantRequest) (registry.GrantResult, error) {
	return registry.GrantResult{}, nil
}
func (s stubDriver) RevokeAccess(context.Context, string) error            { return nil }
func (s stubDriver) ValidateUpdateParameters(_, _ map[string]string) error { return nil }
func (s stubDriver) ValidateAccessParameters(map[string]string) error      { return nil }
func (s stubDriver) ValidateResourceName(string) error                     { return nil }
func (s stubDriver) TemplatedParameters() []string                         { return s.templated }
func (s stubDriver) ValidateParameters(params map[string]string) error {
	for _, k := range s.templated {
		if _, ok := params[k]; ok {
			return fmt.Errorf("declared-templated key %q reached driver validation unresolved", k)
		}
	}
	return nil
}

func TestResolvedParameters(t *testing.T) {
	b := Backend{
		Driver:   stubDriver{templated: []string{"serviceAccount"}},
		Defaults: map[string]string{"zone": "eu"},
		Parameters: map[string]string{
			"serviceAccount": "${name}-${namespace}",
			"location":       "EUROPE-WEST4",
		},
	}

	got, err := b.ResolvedParameters("orders", "tenant1", nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got["serviceAccount"] != "orders-tenant1" || got["location"] != "EUROPE-WEST4" {
		t.Errorf("resolved view: %v", got)
	}

	// CR wins per key before resolution, so a literal CR value
	// overrides a templated backend default.
	got, err = b.ResolvedParameters("orders", "tenant1", map[string]string{"serviceAccount": "fixed-name"})
	if err != nil || got["serviceAccount"] != "fixed-name" {
		t.Errorf("CR override: %v %v", got, err)
	}

	// Backend defaults feed ${backend.X} in parameter templates.
	b.Parameters["serviceAccount"] = "${backend.zone}-${name}"
	if got, err = b.ResolvedParameters("orders", "tenant1", nil); err != nil || got["serviceAccount"] != "eu-orders" {
		t.Errorf("backend ref: %v %v", got, err)
	}

	// Label references are rejected (restricted grammar).
	if _, err := b.ResolvedParameters("orders", "tenant1", map[string]string{"serviceAccount": "${label['site']}"}); err == nil {
		t.Error("label reference accepted in parameter template")
	}

	// A driver without templated keys passes the merged view
	// through untouched, templates and all.
	plain := Backend{Driver: stubDriver{}, Parameters: map[string]string{"serviceAccount": "${name}"}}
	if got, err := plain.ResolvedParameters("orders", "t1", nil); err != nil || got["serviceAccount"] != "${name}" {
		t.Errorf("no-capability passthrough: %v %v", got, err)
	}
}

// Load validates backend parameter defaults at startup, but
// driver-declared templated keys only resolve per resource: they
// get a template syntax check and skip driver value validation.
func TestLoadTemplatedParameterDefaults(t *testing.T) {
	registry.Register("cfgstub", "0.0.1", func(json.RawMessage) (registry.Driver, error) {
		return stubDriver{templated: []string{"serviceAccount"}}, nil
	})

	write := func(t *testing.T, yaml string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, Filename), []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Templated default passes startup despite the stub rejecting
	// any unresolved templated key it sees.
	dir := write(t, `
backends:
- name: be
  driver: cfgstub
  parameters:
    serviceAccount: ${name}-${namespace}
    location: EU
`)
	if _, err := Load(dir); err != nil {
		t.Fatalf("templated default rejected at startup: %v", err)
	}

	// Template syntax errors still crash-loop with a config
	// diagnostic instead of failing every resource at admission.
	dir = write(t, `
backends:
- name: be
  driver: cfgstub
  parameters:
    serviceAccount: ${label['site']}-x
`)
	if _, err := Load(dir); err == nil {
		t.Fatal("label reference in templated default accepted at startup")
	}
}

// The RawMessage detour that lets templated defaults through MUST
// NOT soften the loader's envsubst policy for everything else: a
// ${...} in a non-templated parameter default is still a startup
// error, not a value that travels to the backend verbatim.
func TestLoadRejectsRefsInNonTemplatedDefaults(t *testing.T) {
	registry.Register("cfgstub2", "0.0.1", func(json.RawMessage) (registry.Driver, error) {
		return stubDriver{templated: []string{"serviceAccount"}}, nil
	})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, Filename), []byte(`
backends:
- name: be
  driver: cfgstub2
  parameters:
    location: ${REGION}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), "parameters.location") {
		t.Fatalf("non-templated ${...} default: %v", err)
	}
}

// prefixesRequiredDriver is a driver whose backends must set
// allowedNamePrefixes (registry.NamePrefixesRequired).
type prefixesRequiredDriver struct{ stubDriver }

func (prefixesRequiredDriver) NamePrefixesRequired() string { return "stub isolates by name" }

func TestLoadNamePrefixesRequired(t *testing.T) {
	registry.Register("cfgstub4", "0.0.1", func(json.RawMessage) (registry.Driver, error) {
		return prefixesRequiredDriver{}, nil
	})
	load := func(prefixes string) error {
		dir := t.TempDir()
		y := "backends:\n- name: be\n  driver: cfgstub4\n" + prefixes
		if err := os.WriteFile(filepath.Join(dir, Filename), []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(dir)
		return err
	}
	for _, missing := range []string{"", "  allowedNamePrefixes:\n", "  allowedNamePrefixes: null\n"} {
		if err := load(missing); err == nil || !strings.Contains(err.Error(), "allowedNamePrefixes is required: stub isolates by name") {
			t.Errorf("%q: %v", missing, err)
		}
	}
	for _, ok := range []string{"  allowedNamePrefixes: []\n", "  allowedNamePrefixes:\n  - ${namespace}.\n"} {
		if err := load(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
}

func TestLoadAllowedNamePrefixes(t *testing.T) {
	registry.Register("cfgstub3", "0.0.1", func(json.RawMessage) (registry.Driver, error) {
		return stubDriver{}, nil
	})
	load := func(t *testing.T, prefixes string) (Backend, error) {
		t.Helper()
		dir := t.TempDir()
		y := "backends:\n- name: be\n  driver: cfgstub3\n  defaults:\n    zone: eu\n" + prefixes
		if err := os.WriteFile(filepath.Join(dir, Filename), []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		l, err := Load(dir)
		if err != nil {
			return Backend{}, err
		}
		return l.Backends["be"], nil
	}
	b, err := load(t, "")
	if err != nil || b.RestrictsNames() {
		t.Fatalf("no allowedNamePrefixes: restricts=%v err=%v", b.RestrictsNames(), err)
	}
	b, err = load(t, "  allowedNamePrefixes:\n")
	if err != nil || b.RestrictsNames() {
		t.Fatalf("null allowedNamePrefixes: restricts=%v err=%v", b.RestrictsNames(), err)
	}
	b, err = load(t, "  allowedNamePrefixes: []\n")
	if err != nil || !b.RestrictsNames() || len(b.AllowedNamePrefixes) != 0 {
		t.Fatalf("empty allowedNamePrefixes: %+v err=%v", b.AllowedNamePrefixes, err)
	}
	b, err = load(t, "  allowedNamePrefixes:\n  - site-${namespace}.\n  - ${backend.zone}-${namespace}.\n")
	if err != nil || len(b.AllowedNamePrefixes) != 2 {
		t.Fatalf("templated prefixes: %+v err=%v", b.AllowedNamePrefixes, err)
	}
	for _, bad := range []string{
		"  allowedNamePrefixes:\n  - ${name}.\n",
		"  allowedNamePrefixes:\n  - ${label['x']}.\n",
		"  allowedNamePrefixes:\n  - ${backend.nope}.\n",
		"  allowedNamePrefixes:\n  - ''\n",
		"  allowedNamePrefixes: site-\n",
	} {
		if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "allowedNamePrefixes") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestCheckName(t *testing.T) {
	b := Backend{Name: "stream", Defaults: map[string]string{"zone": "eu"}, AllowedNamePrefixes: []string{"site-${namespace}."}}
	ann := func(v string) map[string]string {
		return map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: v}
	}
	cases := []struct {
		name, resolved, namespace string
		annotations               map[string]string
		wantErr                   string
	}{
		{"own prefix", "site-a.operations.001", "a", nil, ""},
		{"another namespace's topic", "site-b.operations.001", "a", nil, `does not start with a prefix namespace "a" may use`},
		{"dot ends the prefix", "site-a-b.operations.001", "a", nil, "does not start"},
		{"prefix without the dot", "site-a", "a", nil, "does not start"},
		{"annotation", "keycloak-v3-events.001", "keycloak-v3", ann("keycloak-v3-events."), ""},
		{"annotation list with spaces", "site-r.user-states.table.json.001", "b", ann(" keycloak-v3-events. , site-r.user-states. "), ""},
		{"annotation does not widen", "site-r.operations.001", "b", ann("site-r.user-states."), "does not start"},
		{"empty annotation entries", "x", "b", ann(", ,"), "does not start"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := b.CheckName(c.resolved, c.namespace, c.annotations)
			if c.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
	if err := (Backend{}).CheckName("anything", "a", nil); err != nil {
		t.Errorf("unrestricted backend: %v", err)
	}
	only := Backend{Name: "s", AllowedNamePrefixes: []string{}}
	if err := only.CheckName("x.y", "a", nil); err == nil || !strings.Contains(err.Error(), "no names") {
		t.Errorf("annotation-only backend without annotation: %v", err)
	}
	if err := only.CheckName("x.y", "a", ann("x.")); err != nil {
		t.Errorf("annotation-only backend: %v", err)
	}
}
