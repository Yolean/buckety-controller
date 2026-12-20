package keycloak

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/Yolean/y-cluster/pkg/envsubst"
	yaml "sigs.k8s.io/yaml"

	"github.com/Yolean/buckety-controller/pkg/snippet"
)

// defaultCAKey is the key of caSecret that holds the CA, as
// cert-manager names it.
const defaultCAKey = "ca.crt"

// Config is the typed shape of the `config:` block under a keycloak
// backend. Mirrors schema/v0.1/config.schema.json.
type Config struct {
	// URL is the base URL of Keycloak, of its admin API and its
	// token endpoint, as the controller reaches it.
	URL string `json:"url"`
	// ClientID and ClientSecret are the controller's confidential
	// client in the master realm (client credentials grant).
	ClientID     string `json:"clientId" envsubst:"true"`
	ClientSecret string `json:"clientSecret" envsubst:"true"`
	// CASecret names the Secret holding the PEM CA of Keycloak's
	// certificate. The controller verifies its connection against it
	// and copies it into access Secrets as ca.crt. Absent means the
	// system roots, and no ca.crt.
	CASecret *SecretKeyRef `json:"caSecret,omitempty"`
	// IssuerBaseURL, when set, replaces the discovery document's
	// issuer in access Secrets with <issuerBaseUrl>/realms/<realm>:
	// the public URL clients see, where the controller reaches
	// Keycloak in-cluster.
	IssuerBaseURL string `json:"issuerBaseUrl,omitempty"`
	// Snippets says where the realm and feature snippets are and
	// which Buckety parameters they may use.
	Snippets SnippetsConfig `json:"snippets"`
}

// SnippetsConfig locates the snippets ConfigMap and declares the
// parameters snippets may use.
type SnippetsConfig struct {
	// ConfigMap is the name of the snippets ConfigMap in the
	// controller's own namespace.
	ConfigMap string `json:"configMap"`
	// Parameters are the declared Buckety parameters.
	Parameters snippet.Declarations `json:"parameters,omitempty"`
}

// SecretKeyRef names one key of a Secret in any namespace.
type SecretKeyRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Key defaults to ca.crt.
	Key string `json:"key,omitempty"`
}

// configMapNameRE is a DNS subdomain name, which ConfigMap names are.
var configMapNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// declaredKeyRE is what a declared parameter key may be: a Buckety
// parameter key that ${parameters['key']} can name (no quote, no
// bracket) and that is not one of the driver's own keys.
var declaredKeyRE = regexp.MustCompile(`^[A-Za-z0-9][-._A-Za-z0-9]*$`)

func decodeConfig(raw json.RawMessage) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("keycloak config: %w", err)
	}
	if err := envsubst.Apply(&c, envsubst.OSEnv); err != nil {
		return nil, fmt.Errorf("keycloak config: %w", err)
	}
	if c.CASecret != nil && c.CASecret.Key == "" {
		c.CASecret.Key = defaultCAKey
	}
	c.URL = strings.TrimRight(c.URL, "/")
	c.IssuerBaseURL = strings.TrimRight(c.IssuerBaseURL, "/")
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("keycloak config: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	switch {
	case c.URL == "":
		return fmt.Errorf("missing required field %q", "url")
	case c.ClientID == "":
		return fmt.Errorf("missing required field %q", "clientId")
	case c.ClientSecret == "":
		return fmt.Errorf("missing required field %q", "clientSecret")
	case strings.ContainsAny(c.ClientSecret, "\r\n"):
		return fmt.Errorf("clientSecret contains a line break; recreate its Secret without a trailing newline")
	case c.Snippets.ConfigMap == "":
		return fmt.Errorf("missing required field %q", "snippets.configMap")
	case !configMapNameRE.MatchString(c.Snippets.ConfigMap) || len(c.Snippets.ConfigMap) > 253:
		return fmt.Errorf("snippets.configMap %q is not a ConfigMap name", c.Snippets.ConfigMap)
	}
	if err := checkHTTPURL("url", c.URL); err != nil {
		return err
	}
	if c.IssuerBaseURL != "" {
		if err := checkHTTPURL("issuerBaseUrl", c.IssuerBaseURL); err != nil {
			return err
		}
	}
	if c.CASecret != nil && (c.CASecret.Namespace == "" || c.CASecret.Name == "") {
		return fmt.Errorf("caSecret needs namespace and name")
	}
	for k := range c.Snippets.Parameters {
		if slices.Contains(ownParameters, k) {
			return fmt.Errorf("snippets.parameters.%s: %q is one of the driver's own parameters and cannot be declared", k, k)
		}
		if !declaredKeyRE.MatchString(k) {
			return fmt.Errorf("snippets.parameters.%s: a declared key is letters, digits, '-', '_' and '.', starting with a letter or digit", k)
		}
	}
	if err := c.Snippets.Parameters.Compile(); err != nil {
		return fmt.Errorf("snippets.%w", err)
	}
	return nil
}

func checkHTTPURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("%s %q must be an http or https URL without query, fragment or credentials", field, raw)
	}
	return nil
}
