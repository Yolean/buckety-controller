// Package config loads buckety-controller.yaml, and the drop-ins
// beside it in <dir>.d/*.yaml.
//
// The outer file shape (backends[].name/driver/config/defaults) is
// known here. The `config:` block under each backend is delivered
// to the driver factory as json.RawMessage; each driver then
// performs its own strict decode + envsubst on its typed config
// struct (where envsubst:"true" tags live).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/template"
	yclconfig "github.com/Yolean/y-cluster/pkg/configfile"
	yaml "sigs.k8s.io/yaml"
)

// Filename is the conventional name inside the directory passed
// to the controller via `-c <dir>`.
const Filename = "buckety-controller.yaml"

// rawConfig is the outer YAML shape pre-driver-decode.
type rawConfig struct {
	Backends []rawBackend `json:"backends"`
}

type rawBackend struct {
	Name     string            `json:"name"`
	Driver   string            `json:"driver"`
	Config   json.RawMessage   `json:"config"`
	Defaults map[string]string `json:"defaults,omitempty"`
	// Parameters are operator-declared per-backend defaults for
	// Buckety.spec.parameters, merged under each resource's own
	// parameters (the CR wins per key). This is what keeps
	// driver-specific knobs out of portable CRs (issue #17): a
	// gcs backend declares location/uniformBucketLevelAccess here
	// while the CR carries only family-common parameters.
	//
	// RawMessage, not map[string]string, for the same reason as
	// Config: the loader's envsubst policy scan rejects ${...} in
	// untagged strings, and defaults for driver-declared templated
	// keys legitimately carry naming-template references
	// (serviceAccount: ${name}-${namespace}) that resolve per
	// resource, not against the environment. Load decodes and
	// re-imposes the no-${...} policy on every OTHER key.
	Parameters json.RawMessage `json:"parameters,omitempty"`
	// AllowedNamePrefixes confines the names this backend's
	// Bucketies resolve to (Backend.CheckName). RawMessage for the
	// same reason as Parameters: entries carry ${namespace}, which
	// resolves per resource.
	AllowedNamePrefixes json.RawMessage `json:"allowedNamePrefixes,omitempty"`
}

// Backend is a resolved backend after driver factory invocation.
type Backend struct {
	Name       string
	Driver     registry.Driver
	Defaults   map[string]string
	Parameters map[string]string
	// AllowedNamePrefixes are prefix templates, resolved per
	// namespace, that resolved names must start with. nil means
	// names are not restricted; empty means only the namespace
	// annotation's prefixes are allowed.
	AllowedNamePrefixes []string
}

// RestrictsNames reports whether the backend confines resolved
// names to allowed prefixes.
func (b Backend) RestrictsNames() bool { return b.AllowedNamePrefixes != nil }

// NamePrefixes returns the prefixes a Buckety in namespace may
// resolve its name to on this backend: the backend's
// allowedNamePrefixes resolved for the namespace, then the entries
// of the namespace's AnnotationAllowedNamePrefixes annotation.
func (b Backend) NamePrefixes(namespace string, nsAnnotations map[string]string) ([]string, error) {
	out := make([]string, 0, len(b.AllowedNamePrefixes))
	for i, tmpl := range b.AllowedNamePrefixes {
		p, err := resolvePrefix(tmpl, namespace, b.Defaults)
		if err != nil {
			return nil, fmt.Errorf("backend %q allowedNamePrefixes[%d]: %w", b.Name, i, err)
		}
		out = append(out, p)
	}
	for _, p := range strings.Split(nsAnnotations[bucketyv1.AnnotationAllowedNamePrefixes], ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// CheckName reports whether resolved, the name a Buckety in
// namespace resolves to, is one the namespace may use on this
// backend. A backend without allowedNamePrefixes allows any name.
// Admission checks it before a name is frozen, and the reconciler
// on every pass, since the annotation can be withdrawn.
func (b Backend) CheckName(resolved, namespace string, nsAnnotations map[string]string) error {
	if !b.RestrictsNames() {
		return nil
	}
	prefixes, err := b.NamePrefixes(namespace, nsAnnotations)
	if err != nil {
		return err
	}
	for _, p := range prefixes {
		if strings.HasPrefix(resolved, p) {
			return nil
		}
	}
	if len(prefixes) == 0 {
		return fmt.Errorf("%q: backend %q allows namespace %q no names; list prefixes in the Namespace annotation %s", resolved, b.Name, namespace, bucketyv1.AnnotationAllowedNamePrefixes)
	}
	return fmt.Errorf("%q does not start with a prefix namespace %q may use on backend %q (%s); more can be listed in the Namespace annotation %s", resolved, namespace, b.Name, strings.Join(quoteAll(prefixes), ", "), bucketyv1.AnnotationAllowedNamePrefixes)
}

// resolvePrefix resolves one allowedNamePrefixes entry. Prefix
// templates take ${namespace} and ${backend.X} only: they hold for
// every Buckety in the namespace, so its name and labels cannot
// enter them.
func resolvePrefix(tmpl, namespace string, defaults map[string]string) (string, error) {
	if strings.Contains(tmpl, "${name}") {
		return "", fmt.Errorf("%q: prefix templates support ${namespace} and ${backend.X} only", tmpl)
	}
	p, err := template.Resolve(tmpl, template.Inputs{Namespace: namespace, BackendDefaults: defaults})
	if err != nil {
		return "", fmt.Errorf("%q: %w (prefix templates support ${namespace} and ${backend.X} only)", tmpl, err)
	}
	if p == "" {
		return "", fmt.Errorf("%q resolves to an empty prefix, which would allow every name", tmpl)
	}
	return p, nil
}

func quoteAll(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = fmt.Sprintf("%q", v)
	}
	return out
}

// EffectiveParameters merges the backend's parameter defaults
// under the resource's own parameters; the resource wins per key.
// Every validation and EnsureBuckety call operates on this merged
// view, so removing a key from a CR falls back to the backend
// default (and trips immutability checks if that changes an
// immutable knob).
func (b Backend) EffectiveParameters(crParams map[string]string) map[string]string {
	if len(b.Parameters) == 0 {
		return crParams
	}
	out := make(map[string]string, len(b.Parameters)+len(crParams))
	for k, v := range b.Parameters {
		out[k] = v
	}
	for k, v := range crParams {
		out[k] = v
	}
	return out
}

// ResolveName resolves a Buckety's spec.name template (empty
// means metadata.name) against its metadata and this backend's
// defaults. Admission and the reconciler both call this, so they
// cannot disagree on what a template resolves to.
func (b Backend) ResolveName(specName, name, namespace string, labels map[string]string) (string, error) {
	if specName == "" {
		return name, nil
	}
	return template.Resolve(specName, template.Inputs{
		Name:            name,
		Namespace:       namespace,
		Labels:          labels,
		BackendDefaults: b.Defaults,
	})
}

// ResolvedParameters is EffectiveParameters followed by template
// resolution of the keys the driver declares templated, against
// the Buckety's metadata.name/namespace and this backend's
// defaults map. This is THE parameter view every driver call and
// validation operates on; reconcilers and the webhook must not
// hand-roll the resolution or they diverge on which keys resolve.
func (b Backend) ResolvedParameters(bkyName, bkyNamespace string, crParams map[string]string) (map[string]string, error) {
	effective := b.EffectiveParameters(crParams)
	keys := registry.TemplatedParameters(b.Driver)
	if len(keys) == 0 {
		return effective, nil
	}
	return template.ResolveParameters(effective, keys, template.Inputs{
		Name:            bkyName,
		Namespace:       bkyNamespace,
		BackendDefaults: b.Defaults,
	})
}

// Loaded is the result of a successful Load.
type Loaded struct {
	// Backends keyed by name for O(1) lookup from reconcilers.
	Backends map[string]Backend
	// DropIns are the drop-in files that were read, in order.
	DropIns []string
	// Replaced lists each backend that a later file defined again,
	// in the order the replacements happened.
	Replaced []Replacement
}

// Replacement records that File defined backend Name again,
// replacing the entry of Previous.
type Replacement struct {
	Name     string
	File     string
	Previous string
}

// RestrictsNames reports whether any backend sets
// allowedNamePrefixes, which is when the controller reads
// Namespaces.
func (l *Loaded) RestrictsNames() bool {
	for _, b := range l.Backends {
		if b.RestrictsNames() {
			return true
		}
	}
	return false
}

// Lookup returns the backend by name, or false if unknown.
func (l *Loaded) Lookup(name string) (Backend, bool) {
	b, ok := l.Backends[name]
	return b, ok
}

// DropInDir is where Load reads drop-ins for the config directory
// dir: its sibling with the suffix .d, so -c /etc/buckety reads
// /etc/buckety.d/*.yaml. A sibling, not a subdirectory, because a
// Kubernetes Secret volume is read-only and can't hold the
// mount point of a second one.
func DropInDir(dir string) string {
	return filepath.Clean(dir) + ".d"
}

// Load reads <dir>/buckety-controller.yaml and the drop-ins in
// DropInDir(dir), as LoadWithDropIns does.
func Load(dir string) (*Loaded, error) {
	return LoadWithDropIns(dir, DropInDir(dir))
}

// LoadWithDropIns reads <dir>/buckety-controller.yaml, then every
// *.yaml in dropInDir in lexical order, as conf.d directories are
// read. Each file is decoded, envsubst'ed and validated on its own,
// so a YAML anchor can't reach from one file into another. Their
// backends are concatenated: a name that a later file defines again
// replaces the earlier entry as a whole, and a name repeated within
// one file is an error. A missing dropInDir means no drop-ins.
// Files whose names start with a dot are skipped, which leaves out
// the ..data entries of a Secret or ConfigMap volume.
//
// Then it invokes each backend's driver factory. The factory is
// where strict decode of the driver-specific `config:` block and
// per-driver envsubst happens.
func LoadWithDropIns(dir, dropInDir string) (*Loaded, error) {
	var base rawConfig
	if err := yclconfig.Load(dir, Filename, &base); err != nil {
		return nil, err
	}
	if err := validateEntries(&base); err != nil {
		return nil, fmt.Errorf("%s: %w", Filename, err)
	}
	type entry struct {
		raw   rawBackend
		label string
		file  string
	}
	var entries []entry
	at := map[string]int{}
	out := &Loaded{}
	add := func(c rawConfig, file, labelPrefix string) {
		for i, b := range c.Backends {
			e := entry{raw: b, label: fmt.Sprintf("%sbackends[%d] %q", labelPrefix, i, b.Name), file: file}
			if j, ok := at[b.Name]; ok {
				out.Replaced = append(out.Replaced, Replacement{Name: b.Name, File: file, Previous: entries[j].file})
				entries[j] = e
				continue
			}
			at[b.Name] = len(entries)
			entries = append(entries, e)
		}
	}
	add(base, Filename, "")
	files, err := dropInFiles(dropInDir)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		var part rawConfig
		if err := yclconfig.Load(dropInDir, f, &part); err != nil {
			return nil, err
		}
		path := filepath.Join(dropInDir, f)
		if err := validateEntries(&part); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out.DropIns = append(out.DropIns, path)
		add(part, path, path+": ")
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s: no backends configured", Filename)
	}
	out.Backends = make(map[string]Backend, len(entries))
	for _, e := range entries {
		b := e.raw
		label := e.label
		factory, ok := registry.Lookup(b.Driver)
		if !ok {
			return nil, fmt.Errorf("%s: unknown driver %q", label, b.Driver)
		}
		drv, err := factory(b.Config)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		registry.UseBackendDefaults(drv, b.Defaults)
		var parameters map[string]string
		if len(b.Parameters) > 0 {
			if err := yaml.UnmarshalStrict(b.Parameters, &parameters); err != nil {
				return nil, fmt.Errorf("%s: parameters: %w", label, err)
			}
		}
		// Backend parameter defaults are validated at startup so a
		// typo crash-loops with a config diagnostic instead of
		// failing every resource at admission. Defaults for
		// driver-declared templated keys carry unresolved templates
		// (they resolve per resource), so those skip driver value
		// validation here and get a template syntax check instead;
		// every other key re-imposes the loader's envsubst policy
		// that the RawMessage detour bypassed (see rawBackend).
		params := parameters
		tkeys := registry.TemplatedParameters(drv)
		if len(params) > 0 {
			for k, v := range params {
				if !slices.Contains(tkeys, k) && strings.Contains(v, "${") {
					return nil, fmt.Errorf("%s: parameters.%s: ${...} references are not supported here (driver %q does not declare %q as a templated parameter)", label, k, b.Driver, k)
				}
			}
			if len(tkeys) > 0 {
				if _, err := template.ResolveParameters(params, tkeys, template.Inputs{
					Name: "startup-check", Namespace: "startup-check", BackendDefaults: b.Defaults,
				}); err != nil {
					return nil, fmt.Errorf("%s: parameters: %w", label, err)
				}
				params = withoutKeys(params, tkeys)
			}
		}
		if err := drv.ValidateParameters(params); err != nil {
			return nil, fmt.Errorf("%s: parameters: %w", label, err)
		}
		var prefixes []string
		if len(b.AllowedNamePrefixes) > 0 && string(b.AllowedNamePrefixes) != "null" {
			if err := yaml.UnmarshalStrict(b.AllowedNamePrefixes, &prefixes); err != nil {
				return nil, fmt.Errorf("%s: allowedNamePrefixes: %w", label, err)
			}
			if prefixes == nil {
				// An explicit empty list restricts to the annotation.
				prefixes = []string{}
			}
			for j, p := range prefixes {
				if _, err := resolvePrefix(p, "startup-check", b.Defaults); err != nil {
					return nil, fmt.Errorf("%s: allowedNamePrefixes[%d]: %w", label, j, err)
				}
			}
		}
		if prefixes == nil {
			if why := registry.NamePrefixesRequired(drv); why != "" {
				return nil, fmt.Errorf("%s: allowedNamePrefixes is required: %s; list prefixes such as ${namespace}. or set [] to allow only those in Namespace annotations", label, why)
			}
		}
		out.Backends[b.Name] = Backend{
			Name:                b.Name,
			Driver:              drv,
			Defaults:            b.Defaults,
			Parameters:          parameters,
			AllowedNamePrefixes: prefixes,
		}
	}
	return out, nil
}

// withoutKeys returns params minus the listed keys, copying only
// when something is actually dropped.
func withoutKeys(params map[string]string, keys []string) map[string]string {
	drop := false
	for _, k := range keys {
		if _, ok := params[k]; ok {
			drop = true
			break
		}
	}
	if !drop {
		return params
	}
	out := make(map[string]string, len(params))
	for k, v := range params {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// dropInFiles lists the *.yaml names in dir, sorted, or none when
// dir doesn't exist.
func dropInFiles(dir string) ([]string, error) {
	list, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("drop-in dir %s: %w", dir, err)
	}
	var names []string
	for _, e := range list {
		n := e.Name()
		if strings.HasPrefix(n, ".") || !strings.HasSuffix(n, ".yaml") {
			continue
		}
		names = append(names, n)
	}
	return names, nil
}

// validateEntries checks one file's backends: required fields, and
// no name twice within the file.
func validateEntries(c *rawConfig) error {
	seen := make(map[string]struct{}, len(c.Backends))
	for i, b := range c.Backends {
		if b.Name == "" {
			return fmt.Errorf("backends[%d]: missing required field %q", i, "name")
		}
		if b.Driver == "" {
			return fmt.Errorf("backends[%d] %q: missing required field %q", i, b.Name, "driver")
		}
		if _, dup := seen[b.Name]; dup {
			return fmt.Errorf("duplicate backend name %q", b.Name)
		}
		seen[b.Name] = struct{}{}
	}
	return nil
}
