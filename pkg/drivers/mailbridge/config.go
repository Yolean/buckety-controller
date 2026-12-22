package mailbridge

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/Yolean/y-cluster/pkg/envsubst"
	yaml "sigs.k8s.io/yaml"

	"github.com/Yolean/buckety-controller/pkg/drivers/mail"
)

// Default keys of the referenced Secrets.
const (
	defaultAccountsKey = "accounts.json"
	defaultCAKey       = "ca.crt"
)

// Config is the typed shape of the `config:` block under a
// mailbridge backend. Mirrors schema/v0.1/config.schema.json.
type Config struct {
	// Sender: domain, and the optional localPart constraints.
	mail.Sender
	// Endpoint is the bridge's HTTPS base URL, as workloads reach it;
	// it is the access Secrets' endpoint.
	Endpoint string `json:"endpoint"`
	// CASecretRef names the PEM CA of the bridge's certificate, for a
	// private CA. It is copied into access Secrets as ca.crt.
	CASecretRef *mail.SecretRef `json:"caSecretRef,omitempty"`
	// AccountsSecretRef names the Secret the bridge mounts its
	// accounts file from, and the key that holds the file.
	AccountsSecretRef mail.SecretRef `json:"accountsSecretRef"`
}

func decodeConfig(raw json.RawMessage) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("mailbridge config: %w", err)
	}
	if err := envsubst.Apply(&c, envsubst.OSEnv); err != nil {
		return nil, fmt.Errorf("mailbridge config: %w", err)
	}
	c.Endpoint = strings.TrimRight(c.Endpoint, "/")
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("mailbridge config: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if err := c.Sender.Validate(); err != nil {
		return err
	}
	if c.Endpoint == "" {
		return fmt.Errorf("missing required field %q", "endpoint")
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("endpoint %q must be an https URL without query, fragment or credentials: mailbridge takes mail over HTTPS only", c.Endpoint)
	}
	if c.AccountsSecretRef.Name == "" {
		return fmt.Errorf("missing required field %q", "accountsSecretRef")
	}
	if err := c.AccountsSecretRef.Complete("accountsSecretRef", defaultAccountsKey); err != nil {
		return err
	}
	if c.CASecretRef != nil {
		if err := c.CASecretRef.Complete("caSecretRef", defaultCAKey); err != nil {
			return err
		}
	}
	return nil
}
