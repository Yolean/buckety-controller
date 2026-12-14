package kadm

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"

	"github.com/Yolean/y-cluster/pkg/envsubst"
	yaml "sigs.k8s.io/yaml"
)

// Security protocols, with Kafka's names for them.
const (
	protocolPlaintext     = "PLAINTEXT"
	protocolSSL           = "SSL"
	protocolSASLPlaintext = "SASL_PLAINTEXT"
	protocolSASLSSL       = "SASL_SSL"
)

// defaultCAKey is the key of caSecret that holds the CA, as
// cert-manager names it.
const defaultCAKey = "ca.crt"

// Config is the typed shape of the `config:` block under a kadm
// backend in buckety-controller.yaml. Matches
// pkg/drivers/kadm/schema/v0.2/config.schema.json.
//
// Two connections are configured here: the controller's own admin
// connection (seedBrokers, clientID, admin), and the one written to
// every access Secret for clients (clientBootstrap,
// securityProtocol, caSecret). securityProtocol is what turns on a
// SCRAM credential and ACLs per access; without it the driver
// writes the v0.1 Secret (bootstrap and topic) to every access.
type Config struct {
	// SeedBrokers is the admin connection's bootstrap address list
	// (host:port).
	SeedBrokers []string `json:"seedBrokers"`
	// ClientID is advertised to the broker; empty means use the
	// kgo default.
	ClientID string `json:"clientID,omitempty"`
	// Admin secures the controller's own connection. Absent means
	// PLAINTEXT without authentication.
	Admin *AdminConfig `json:"admin,omitempty"`
	// ClientBootstrap is the address written to access Secrets as
	// `bootstrap`. Empty means seedBrokers, comma-joined.
	ClientBootstrap string `json:"clientBootstrap,omitempty"`
	// SecurityProtocol is the clients' protocol, SASL_SSL or
	// SASL_PLAINTEXT, written to access Secrets. Set, each access
	// gets its own SCRAM-SHA-512 credential and ACLs by role.
	SecurityProtocol string `json:"securityProtocol,omitempty"`
	// CASecret names the Secret holding the CA that signed the
	// brokers' certificate. The controller reads it through the
	// Kubernetes API to verify brokers on a TLS admin connection,
	// and copies it into access Secrets as `ca.crt` when
	// securityProtocol is SASL_SSL. Absent means the system roots,
	// and no `ca.crt`.
	CASecret *SecretKeyRef `json:"caSecret,omitempty"`
}

// AdminConfig is the controller's own connection: the protocol and,
// for SASL_*, its SCRAM-SHA-512 credential. The account must be a
// super user, or hold ALTER and DESCRIBE on the cluster plus the
// topic operations the driver performs.
type AdminConfig struct {
	// SecurityProtocol is PLAINTEXT, SSL, SASL_PLAINTEXT or SASL_SSL.
	SecurityProtocol string `json:"securityProtocol"`
	// Username and Password are the admin's SCRAM-SHA-512
	// credential, required with SASL_*. Typically ${VAR} from a
	// Secret the controller Deployment maps into its env.
	Username string `json:"username,omitempty" envsubst:"true"`
	Password string `json:"password,omitempty" envsubst:"true"`
}

// SecretKeyRef names one key of a Secret in any namespace.
type SecretKeyRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Key defaults to ca.crt.
	Key string `json:"key,omitempty"`
}

// decodeConfig strictly decodes raw JSON into Config, applies
// envsubst to tagged fields and checks the combination.
func decodeConfig(raw json.RawMessage) (*Config, error) {
	var c Config
	// sigs.k8s.io/yaml.UnmarshalStrict converts JSON->Go map then
	// strict-decodes into the typed struct, rejecting unknown keys.
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("kadm config: %w", err)
	}
	if err := envsubst.Apply(&c, envsubst.OSEnv); err != nil {
		return nil, fmt.Errorf("kadm config: %w", err)
	}
	if c.CASecret != nil && c.CASecret.Key == "" {
		c.CASecret.Key = defaultCAKey
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("kadm config: %w", err)
	}
	return &c, nil
}

// validHostPort accepts what the schema's pattern
// ^[^,\s]+:[0-9]+$ does for one clientBootstrap entry: a non-empty
// host without whitespace or comma, and a numeric port. An IPv6
// literal is bracketed, as in "[::1]:9092".
func validHostPort(a string) bool {
	if strings.ContainsAny(a, ", \t\r\n\v\f") {
		return false
	}
	host, port, err := net.SplitHostPort(a)
	if err != nil || host == "" || port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (c *Config) validate() error {
	if len(c.SeedBrokers) == 0 {
		return fmt.Errorf("missing required field %q", "seedBrokers")
	}
	if c.ClientBootstrap != "" {
		for _, a := range strings.Split(c.ClientBootstrap, ",") {
			if !validHostPort(a) {
				return fmt.Errorf("clientBootstrap %q must be a comma-separated list of host:port", c.ClientBootstrap)
			}
		}
	}
	switch c.SecurityProtocol {
	case "", protocolSASLPlaintext, protocolSASLSSL:
	default:
		return fmt.Errorf("securityProtocol %q must be %s or %s; omit it for no per-access credentials", c.SecurityProtocol, protocolSASLSSL, protocolSASLPlaintext)
	}
	adminProtocol := c.adminProtocol()
	if a := c.Admin; a != nil {
		switch a.SecurityProtocol {
		case protocolSASLPlaintext, protocolSASLSSL:
			if a.Username == "" || a.Password == "" {
				return fmt.Errorf("admin.username and admin.password are required with admin.securityProtocol %s", a.SecurityProtocol)
			}
			if strings.ContainsAny(a.Password, "\r\n") {
				// The usual cause is a Secret created from a file that
				// ends in a newline.
				return fmt.Errorf("admin.password contains a line break; recreate its Secret without a trailing newline")
			}
		case protocolPlaintext, protocolSSL:
			if a.Username != "" || a.Password != "" {
				return fmt.Errorf("admin.username and admin.password need admin.securityProtocol %s or %s", protocolSASLSSL, protocolSASLPlaintext)
			}
		case "":
			return fmt.Errorf("missing required field %q", "admin.securityProtocol")
		default:
			return fmt.Errorf("admin.securityProtocol %q must be one of %s, %s, %s, %s", a.SecurityProtocol, protocolPlaintext, protocolSSL, protocolSASLPlaintext, protocolSASLSSL)
		}
	}
	if c.SecurityProtocol != "" && !saslProtocol(adminProtocol) {
		// Without SASL the controller is User:ANONYMOUS, which would
		// have to be a super user: every client of that listener
		// would bypass the ACLs the driver writes.
		return fmt.Errorf("securityProtocol %s needs the controller to authenticate: set admin.securityProtocol to %s or %s with admin.username and admin.password", c.SecurityProtocol, protocolSASLSSL, protocolSASLPlaintext)
	}
	if c.SecurityProtocol == protocolSASLSSL && !tlsProtocol(adminProtocol) {
		// AlterUserScramCredentials carries the salted password, from
		// which SCRAM derives the client key: minting over plaintext
		// would hand every credential to whoever sees the traffic.
		return fmt.Errorf("securityProtocol %s needs an encrypted admin connection, since minted credentials travel on it: set admin.securityProtocol to %s", protocolSASLSSL, protocolSASLSSL)
	}
	if c.SecurityProtocol != "" && strings.Contains(c.Admin.Username, ".") {
		// Per-access users are <namespace>.<accessName>: a dotted
		// name could be some BucketyAccess's, which would mint over
		// the controller's own credential.
		return fmt.Errorf("admin.username %q has the form <namespace>.<accessName> of per-access users; pick a name without a dot", c.Admin.Username)
	}
	if s := c.CASecret; s != nil {
		if s.Namespace == "" || s.Name == "" {
			return fmt.Errorf("caSecret.namespace and caSecret.name are required")
		}
		if c.SecurityProtocol != protocolSASLSSL && !tlsProtocol(adminProtocol) {
			return fmt.Errorf("caSecret is used only with TLS: securityProtocol %s or a TLS admin.securityProtocol", protocolSASLSSL)
		}
	}
	return nil
}

// adminProtocol is the admin connection's protocol.
func (c *Config) adminProtocol() string {
	if c.Admin == nil {
		return protocolPlaintext
	}
	return c.Admin.SecurityProtocol
}

// bootstrap is the address written to access Secrets.
func (c *Config) bootstrap() string {
	if c.ClientBootstrap != "" {
		return c.ClientBootstrap
	}
	return strings.Join(c.SeedBrokers, ",")
}

func tlsProtocol(p string) bool { return p == protocolSSL || p == protocolSASLSSL }

func saslProtocol(p string) bool { return p == protocolSASLPlaintext || p == protocolSASLSSL }
