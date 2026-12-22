package sendgrid

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Yolean/y-cluster/pkg/envsubst"
	yaml "sigs.k8s.io/yaml"

	"github.com/Yolean/buckety-controller/pkg/drivers/mail"
)

// Regions are SendGrid's API base URLs by region, as mailbridge's
// sendgrid upstream has them.
var Regions = map[string]string{
	"default": "https://api.sendgrid.com",
	"eu":      "https://api.eu.sendgrid.com",
}

// Slots are the key slot names: two, so that a cluster rotates
// within SendGrid's limit of 100 keys per account.
var Slots = []string{"a", "b"}

// defaultKeyKey is the key of a slot's Secret that holds the API key.
const defaultKeyKey = "apiKey"

// Config is the typed shape of the `config:` block under a sendgrid
// backend. Mirrors schema/v0.1/config.schema.json.
type Config struct {
	// Sender: domain, and the optional localPart constraints.
	mail.Sender
	// Region selects the API host: default or eu.
	Region string `json:"region"`
	// Keys are the key slots, a and b, each a Secret with the
	// cluster's SendGrid key.
	Keys map[string]Slot `json:"keys"`
	// Active is the slot whose key access Secrets get.
	Active string `json:"active"`
}

// Slot is one key slot.
type Slot struct {
	// SecretRef names the Secret holding the key, a name in the
	// controller's namespace or {namespace, name, key}; key defaults
	// to apiKey.
	SecretRef mail.SecretRef `json:"secretRef"`
}

func decodeConfig(raw json.RawMessage) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("sendgrid config: %w", err)
	}
	if err := envsubst.Apply(&c, envsubst.OSEnv); err != nil {
		return nil, fmt.Errorf("sendgrid config: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("sendgrid config: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if err := c.Sender.Validate(); err != nil {
		return err
	}
	if c.Region == "" {
		return fmt.Errorf("missing required field %q (default or eu)", "region")
	}
	if _, ok := Regions[c.Region]; !ok {
		return fmt.Errorf("region %q is not default or eu", c.Region)
	}
	if len(c.Keys) == 0 {
		return fmt.Errorf("missing required field %q (slots a and b)", "keys")
	}
	names := make([]string, 0, len(c.Keys))
	for name := range c.Keys {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !contains(Slots, name) {
			return fmt.Errorf("keys.%s: the key slots are %s", name, strings.Join(Slots, " and "))
		}
		slot := c.Keys[name]
		if err := slot.SecretRef.Complete("keys."+name+".secretRef", defaultKeyKey); err != nil {
			return err
		}
		c.Keys[name] = slot
	}
	if c.Active == "" {
		return fmt.Errorf("missing required field %q (the slot whose key accesses get)", "active")
	}
	if _, ok := c.Keys[c.Active]; !ok {
		return fmt.Errorf("active %q is not a slot under keys (%s)", c.Active, strings.Join(names, ", "))
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
