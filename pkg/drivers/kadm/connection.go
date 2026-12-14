package kadm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// caTTL is how long a CA read from caSecret is used before it is
// read again. A replaced CA reaches new admin connections and access
// Secrets within it, without a controller restart.
const caTTL = time.Minute

// dialTimeout matches kgo's default for its own dialer.
const dialTimeout = 10 * time.Second

// clientOpts are the kgo options for the admin connection. The TLS
// dialer reads the CA per dial (cached for caTTL), so a client built
// before the Secret reader is wired, or before the CA Secret exists,
// fails its dials rather than the controller's start.
func (d *Driver) clientOpts() []kgo.Opt {
	cfg := d.cfg
	opts := []kgo.Opt{kgo.SeedBrokers(cfg.SeedBrokers...)}
	if cfg.ClientID != "" {
		opts = append(opts, kgo.ClientID(cfg.ClientID))
	}
	p := cfg.adminProtocol()
	if tlsProtocol(p) {
		opts = append(opts, kgo.Dialer(d.dialTLS))
	}
	if saslProtocol(p) {
		auth := scram.Auth{User: cfg.Admin.Username, Pass: cfg.Admin.Password}
		opts = append(opts, kgo.SASL(auth.AsSha512Mechanism()))
	}
	return opts
}

// dialTLS dials a broker with TLS, verifying its certificate against
// the CA from caSecret (system roots without one) and the host name
// it was dialed by.
func (d *Driver) dialTLS(ctx context.Context, network, host string) (net.Conn, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if d.cfg.CASecret != nil {
		ca, err := d.ca(ctx)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = ca.pool
	}
	server, _, err := net.SplitHostPort(host)
	if err != nil {
		return nil, fmt.Errorf("kadm: broker address %q: %w", host, err)
	}
	cfg.ServerName = server
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: dialTimeout}, Config: cfg}
	return dialer.DialContext(ctx, network, host)
}

// caCache holds the CA last read from caSecret.
type caCache struct {
	mu   sync.Mutex
	read registry.SecretReader
	pem  []byte
	pool *x509.CertPool
	// err is the last read's failure while no CA was read yet; it is
	// answered until caTTL has passed, so a missing Secret costs one
	// API read a minute, not one per connection.
	err     error
	fetched time.Time
}

// caBundle is the CA as read: the PEM copied into access Secrets and
// the pool admin connections verify brokers with.
type caBundle struct {
	pem  []byte
	pool *x509.CertPool
}

// UseSecretReader receives the controller's uncached Secret reader
// (registry.UseSecretReader), through which caSecret is read.
func (d *Driver) UseSecretReader(r registry.SecretReader) {
	d.caCache.mu.Lock()
	defer d.caCache.mu.Unlock()
	d.caCache.read = r
}

// ca returns the CA from caSecret, read at most caTTL ago.
func (d *Driver) ca(ctx context.Context) (caBundle, error) {
	c := &d.caCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := d.clock()
	if now.Sub(c.fetched) < caTTL {
		if c.pool != nil {
			return caBundle{pem: c.pem, pool: c.pool}, nil
		}
		if c.err != nil {
			return caBundle{}, c.err
		}
	}
	ref := d.cfg.CASecret
	if c.read == nil {
		return caBundle{}, fmt.Errorf("kadm: caSecret %s/%s: no Secret reader is wired to the driver", ref.Namespace, ref.Name)
	}
	b, err := readCA(ctx, c.read, ref)
	if err == nil || ctx.Err() == nil {
		// A read the caller gave up on says nothing about the Secret:
		// the next caller reads again.
		c.fetched = now
	}
	if err != nil {
		if c.pool != nil {
			// The CA read before stays valid: an API server blip must
			// not break every new connection. The failure is retried
			// after caTTL.
			logr.FromContextOrDiscard(ctx).Error(err, "kadm: keeping the CA read before")
			return caBundle{pem: c.pem, pool: c.pool}, nil
		}
		if ctx.Err() == nil {
			c.err = err
		}
		return caBundle{}, err
	}
	c.pem, c.pool, c.err = b.pem, b.pool, nil
	return b, nil
}

// readCA reads caSecret. Only its CERTIFICATE blocks are kept, so
// that a key pointing at a bundle with a private key does not copy
// the key into every access Secret.
func readCA(ctx context.Context, read registry.SecretReader, ref *SecretKeyRef) (caBundle, error) {
	data, err := read(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return caBundle{}, fmt.Errorf("kadm: read caSecret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	var certs []byte
	rest := data[ref.Key]
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})...)
		}
	}
	pool := x509.NewCertPool()
	if len(certs) == 0 || !pool.AppendCertsFromPEM(certs) {
		return caBundle{}, fmt.Errorf("kadm: caSecret %s/%s: key %q holds no PEM certificate", ref.Namespace, ref.Name, ref.Key)
	}
	return caBundle{pem: certs, pool: pool}, nil
}

func (d *Driver) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}
