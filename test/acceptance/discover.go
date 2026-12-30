package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

// controllerConfigFile is the key of the controller's config, in the
// Secret or ConfigMap its Deployment mounts.
const controllerConfigFile = "buckety-controller.yaml"

// backend is what the suite knows about one backend: the parts of the
// controller's config that decide what a Buckety on it must look like,
// and the operator's settings for the test.
type backend struct {
	// The controller's config, in its own words.
	Name                string            `json:"name"`
	Driver              string            `json:"driver"`
	Parameters          map[string]string `json:"parameters,omitempty"`
	AllowedNamePrefixes *[]string         `json:"allowedNamePrefixes,omitempty"`
	Config              backendConfig     `json:"config,omitempty"`

	// Test is only in the suite's own config file.
	Test testSettings `json:"test,omitempty"`
}

// backendConfig has the driver config keys that the suite reads. The
// others, credentials among them, are not decoded.
type backendConfig struct {
	SecurityProtocol string `json:"securityProtocol,omitempty"` // kadm
	NamePrefix       string `json:"namePrefix,omitempty"`       // mysql
	LocalPart        *struct {
		Enum []string `json:"enum,omitempty"`
	} `json:"localPart,omitempty"` // mail
	Snippets struct {
		ConfigMap string `json:"configMap,omitempty"`
	} `json:"snippets,omitempty"` // keycloak
}

// testSettings are an operator's choices for one backend.
type testSettings struct {
	// Skip leaves the backend out, with this reason.
	Skip string `json:"skip,omitempty"`
	// Name is the spec.name template of the test's Bucketies.
	Name string `json:"name,omitempty"`
	// Parameters are the test Bucketies' spec.parameters.
	Parameters map[string]string `json:"parameters,omitempty"`
	// AccessParameters are the test accesses' spec.parameters.
	AccessParameters map[string]string `json:"accessParameters,omitempty"`
	// MailTo receives one mail per use of a mail backend.
	MailTo string `json:"mailTo,omitempty"`
	// Emulator says that a gcs backend is an emulator.
	Emulator bool `json:"emulator,omitempty"`
}

// suiteConfig is the file given with --config.
type suiteConfig struct {
	// Discover false: the backends are those listed here, and the
	// controller's config is not read.
	Discover *bool     `json:"discover,omitempty"`
	Backends []backend `json:"backends"`
}

func loadSuiteConfig(file string) (suiteConfig, error) {
	var c suiteConfig
	if file == "" {
		return c, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return c, err
	}
	if err := yaml.UnmarshalStrict(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

// discovered is the installation as the suite found it.
type discovered struct {
	deployment *appsv1.Deployment
	backends   []backend
	// failurePolicy of the admission webhook: Fail, Ignore, none when
	// there is no webhook, or unknown when it could not be read.
	failurePolicy string
	notes         []string
}

// discover reads the controller's Deployment, the backends in its
// config and its webhook's failurePolicy, and lays the suite's config
// over the backends.
func discover(ctx context.Context, c client.Client, namespace, name string, sc suiteConfig) (*discovered, error) {
	d := &discovered{deployment: &appsv1.Deployment{}}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, d.deployment); err != nil {
		return nil, fmt.Errorf("the controller's Deployment %s/%s: %w", namespace, name, err)
	}
	var err error
	if d.failurePolicy, err = webhookFailurePolicy(ctx, c); err != nil {
		d.failurePolicy = "unknown"
		d.notes = append(d.notes, fmt.Sprintf("the webhook configuration could not be read: %v", err))
	}
	var found []backend
	if sc.Discover == nil || *sc.Discover {
		if found, err = readControllerConfig(ctx, c, d.deployment); err != nil {
			return nil, fmt.Errorf("discover the backends: %w (list them in --config with discover: false instead)", err)
		}
	}
	if d.backends, err = overlay(found, sc.Backends); err != nil {
		return nil, err
	}
	for i := range d.backends {
		b := &d.backends[i]
		if b.Driver == "gcs" && onEmulator(d.deployment) {
			b.Test.Emulator = true
		}
		if b.Driver == "keycloak" && b.Test.Skip == "" {
			if err := keycloakDefaults(ctx, c, namespace, b); err != nil {
				b.Test.Skip = fmt.Sprintf("%v; set test.parameters.realm and test.accessParameters.clientId in --config", err)
			}
		}
	}
	return d, nil
}

// overlay lays the listed backends over the found ones: a listed name
// that was found contributes its test settings and any config it
// states, others are added.
func overlay(found, listed []backend) ([]backend, error) {
	out := slices.Clone(found)
	for _, l := range listed {
		if l.Name == "" {
			return nil, errors.New("a backend in --config has no name")
		}
		i := slices.IndexFunc(out, func(b backend) bool { return b.Name == l.Name })
		if i < 0 {
			if l.Driver == "" {
				return nil, fmt.Errorf("backend %q in --config is not in the controller's config, and has no driver", l.Name)
			}
			out = append(out, l)
			continue
		}
		if l.Driver != "" && l.Driver != out[i].Driver {
			return nil, fmt.Errorf("backend %q has driver %q in --config and %q in the controller's config", l.Name, l.Driver, out[i].Driver)
		}
		out[i].Test = l.Test
	}
	return out, nil
}

// readControllerConfig finds the objects that the controller's config
// directory and its drop-in directory are mounted from, and decodes
// the backends in them as the controller does: buckety-controller.yaml,
// then the drop-ins' *.yaml keys in lexical order, where a later
// backend of the same name replaces the earlier one. The config may
// hold credentials, so no error quotes it.
func readControllerConfig(ctx context.Context, c client.Client, d *appsv1.Deployment) ([]backend, error) {
	dir, dropInDir := configDirs(d)
	volume := volumeAt(d, dir)
	if volume == nil {
		return nil, fmt.Errorf("Deployment %s mounts no volume at its config directory", d.Name)
	}
	files, err := volumeFiles(ctx, c, d.Namespace, volume)
	if err != nil {
		return nil, err
	}
	raw, ok := files[controllerConfigFile]
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("volume %s has no %s", volume.Name, controllerConfigFile)
	}
	out, err := parseBackends(raw, controllerConfigFile)
	if err != nil {
		return nil, err
	}
	if v := volumeAt(d, dropInDir); v != nil {
		dropIns, err := volumeFiles(ctx, c, d.Namespace, v)
		if err != nil {
			return nil, err
		}
		out, err = withDropIns(out, dropIns)
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s has no backends", controllerConfigFile)
	}
	return out, nil
}

// withDropIns adds the backends of each *.yaml file, in lexical order
// of the names, to base; a name defined again replaces the earlier
// entry in its place. Names starting with a dot are skipped, as the
// controller skips them.
func withDropIns(base []backend, files map[string][]byte) ([]backend, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		if !strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".yaml") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := append([]backend(nil), base...)
	for _, n := range names {
		bs, err := parseBackends(files[n], n)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			i := slices.IndexFunc(out, func(o backend) bool { return o.Name == b.Name })
			if i < 0 {
				out = append(out, b)
				continue
			}
			out[i] = b
		}
	}
	return out, nil
}

// volumeFiles reads the keys of the Secret or ConfigMap that a volume
// is mounted from. An optional source that does not exist has none.
func volumeFiles(ctx context.Context, c client.Client, namespace string, volume *corev1.Volume) (map[string][]byte, error) {
	switch {
	case volume.Secret != nil:
		var s corev1.Secret
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: volume.Secret.SecretName}, &s)
		if apierrors.IsNotFound(err) && volume.Secret.Optional != nil && *volume.Secret.Optional {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return s.Data, nil
	case volume.ConfigMap != nil:
		var cm corev1.ConfigMap
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: volume.ConfigMap.Name}, &cm)
		if apierrors.IsNotFound(err) && volume.ConfigMap.Optional != nil && *volume.ConfigMap.Optional {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out := make(map[string][]byte, len(cm.Data))
		for k, v := range cm.Data {
			out[k] = []byte(v)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("volume %s is neither a Secret nor a ConfigMap", volume.Name)
	}
}

// parseControllerConfig decodes a whole config of one file.
func parseControllerConfig(raw []byte) ([]backend, error) {
	bs, err := parseBackends(raw, controllerConfigFile)
	if err != nil {
		return nil, err
	}
	if len(bs) == 0 {
		return nil, fmt.Errorf("%s has no backends", controllerConfigFile)
	}
	return bs, nil
}

func parseBackends(raw []byte, file string) ([]backend, error) {
	var cfg struct {
		Backends []backend `json:"backends"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s does not parse (the error is not shown, it may quote a credential)", file)
	}
	return cfg.Backends, nil
}

// configDirs are the controller's -c directory and its drop-in
// directory: --config-d, else the -c directory with the suffix .d.
func configDirs(d *appsv1.Deployment) (string, string) {
	dir, dropInDir := "/etc/buckety", ""
	for _, c := range d.Spec.Template.Spec.Containers {
		for i, a := range c.Args {
			flag := strings.TrimLeft(a, "-")
			if flag == a {
				continue
			}
			value := func(name string) (string, bool) {
				if v, ok := strings.CutPrefix(flag, name+"="); ok {
					return v, true
				}
				if flag == name && i+1 < len(c.Args) {
					return c.Args[i+1], true
				}
				return "", false
			}
			if v, ok := value("c"); ok {
				dir = v
			} else if v, ok := value("config-d"); ok {
				dropInDir = v
			}
		}
	}
	if dropInDir == "" {
		dropInDir = path.Clean(dir) + ".d"
	}
	return dir, dropInDir
}

// configVolume is the volume mounted at the directory of the
// controller's -c argument.
func configVolume(d *appsv1.Deployment) (*corev1.Volume, error) {
	dir, _ := configDirs(d)
	if v := volumeAt(d, dir); v != nil {
		return v, nil
	}
	return nil, fmt.Errorf("Deployment %s mounts no volume at its config directory", d.Name)
}

// volumeAt is the volume that a container mounts at dir, or nil.
func volumeAt(d *appsv1.Deployment, dir string) *corev1.Volume {
	spec := d.Spec.Template.Spec
	for _, c := range spec.Containers {
		for _, m := range c.VolumeMounts {
			if path.Clean(m.MountPath) != path.Clean(dir) {
				continue
			}
			for i := range spec.Volumes {
				if spec.Volumes[i].Name == m.Name {
					return &spec.Volumes[i]
				}
			}
		}
	}
	return nil
}

// onEmulator reports whether the controller's gcs client is pointed at
// an emulator.
func onEmulator(d *appsv1.Deployment) bool {
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "STORAGE_EMULATOR_HOST" && (e.Value != "" || e.ValueFrom != nil) {
				return true
			}
		}
	}
	return false
}

// webhookFailurePolicy finds the validating webhook on the buckety API
// group.
func webhookFailurePolicy(ctx context.Context, c client.Client) (string, error) {
	var l admissionv1.ValidatingWebhookConfigurationList
	if err := c.List(ctx, &l); err != nil {
		return "", err
	}
	policy := "none"
	for _, conf := range l.Items {
		for _, w := range conf.Webhooks {
			if !slices.ContainsFunc(w.Rules, func(r admissionv1.RuleWithOperations) bool {
				return slices.Contains(r.APIGroups, bucketyv1.GroupName)
			}) {
				continue
			}
			// Fail is the API's default.
			if w.FailurePolicy == nil || *w.FailurePolicy == admissionv1.Fail {
				return string(admissionv1.Fail), nil
			}
			policy = string(*w.FailurePolicy)
		}
	}
	return policy, nil
}

// keycloakDefaults fills in what a realm needs beyond the backend's
// own defaults: which client the access reads. The first confidential
// client of the default realm snippet will do, one with a service
// account before others, since that one can get a token by itself.
func keycloakDefaults(ctx context.Context, c client.Client, namespace string, b *backend) error {
	if b.Test.AccessParameters["clientId"] != "" {
		return nil
	}
	snippet := b.Test.Parameters["realm"]
	if snippet == "" {
		snippet = b.Parameters["realm"]
	}
	if snippet == "" {
		return errors.New("the backend has no default realm snippet")
	}
	if b.Config.Snippets.ConfigMap == "" {
		return errors.New("the backend's snippets ConfigMap is not known")
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: b.Config.Snippets.ConfigMap}, &cm); err != nil {
		if apierrors.IsForbidden(err) {
			return fmt.Errorf("not allowed to read the snippets ConfigMap %s", b.Config.Snippets.ConfigMap)
		}
		return fmt.Errorf("read the snippets ConfigMap: %w", err)
	}
	// realm may list several snippets; clients may be in any.
	best := ""
	for key := range strings.SplitSeq(snippet, ",") {
		id, serviceAccount := confidentialClient(cm.Data[strings.TrimSpace(key)])
		if id != "" && (best == "" || serviceAccount) {
			best = id
		}
	}
	if best == "" {
		return fmt.Errorf("realm snippet %s defines no confidential client", snippet)
	}
	params := map[string]string{"clientId": best}
	for k, v := range b.Test.AccessParameters {
		params[k] = v
	}
	b.Test.AccessParameters = params
	return nil
}

// confidentialClient returns the clientId template of a confidential
// client in a realm snippet, and whether it has a service account.
func confidentialClient(snippet string) (id string, serviceAccount bool) {
	var realm struct {
		Clients []struct {
			ClientID        string `json:"clientId"`
			PublicClient    any    `json:"publicClient"`
			BearerOnly      any    `json:"bearerOnly"`
			ServiceAccounts any    `json:"serviceAccountsEnabled"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(snippet), &realm); err != nil {
		return "", false
	}
	for _, cl := range realm.Clients {
		if cl.ClientID == "" || cl.PublicClient == true || cl.BearerOnly == true {
			continue
		}
		if cl.ServiceAccounts == true {
			return cl.ClientID, true
		}
		if id == "" {
			id = cl.ClientID
		}
	}
	return id, false
}
