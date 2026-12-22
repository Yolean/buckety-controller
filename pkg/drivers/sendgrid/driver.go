// Package sendgrid is the sendgrid driver of the mail family
// (docs/mail.md): a Buckety is a sender, <resolved name>@<domain>,
// and a BucketyAccess hands a workload the cluster's SendGrid key and
// the region's API host, so it calls SendGrid directly.
//
// Every access gets the same key, the one in the active key slot, as
// the s3 driver hands out its root keys: grant writes nothing at
// SendGrid and revoke has nothing to delete. Rotation is the
// operator's: a new key into the unused slot, active switched to it,
// and a controller restart, after which every access Secret of the
// backend is rewritten within one periodic re-check. The slot, never
// the key, is on each Secret (annotation buckety.yolean.se/key-slot)
// and in each access's status.principal (keys.<slot>).
package sendgrid

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Yolean/buckety-controller/pkg/drivers/mail"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// DriverName matches backends[].driver in buckety-controller.yaml.
const DriverName = "sendgrid"

// version is the driver SemVer. Injected at build time via
//
//	-ldflags '-X github.com/Yolean/buckety-controller/pkg/drivers/sendgrid.version=0.1.0'
//
// per SPEC Driver versioning. Default keeps tests building.
var version = "0.1.0"

// AnnotationKeySlot is the annotation on access Secrets that names
// the slot their key came from.
const AnnotationKeySlot = registry.AnnotationPrefix + "key-slot"

func init() {
	registry.Register(DriverName, version, factory)
}

func factory(raw json.RawMessage) (registry.Driver, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	return &Driver{cfg: cfg}, nil
}

// Driver implements registry.Driver for SendGrid.
type Driver struct {
	cfg     *Config
	secrets mail.SecretCache
}

func (d *Driver) Name() string    { return DriverName }
func (d *Driver) Version() string { return version }

// UseSecretReader receives the controller's uncached Secret reader,
// through which the key slots are read.
func (d *Driver) UseSecretReader(r registry.SecretReader) { d.secrets.Use(r) }

// activeKey reads the active slot's key. SendGrid documents no way
// to check a key without sending mail, so it is checked for shape
// only: present, one line.
func (d *Driver) activeKey(ctx context.Context) (string, error) {
	slot := d.cfg.Keys[d.cfg.Active]
	b, err := d.secrets.Value(ctx, slot.SecretRef)
	if err != nil {
		return "", fmt.Errorf("sendgrid: keys.%s: %w", d.cfg.Active, err)
	}
	key := string(b)
	if strings.ContainsAny(key, "\r\n \t") {
		return "", fmt.Errorf("sendgrid: keys.%s: the key in Secret %s contains whitespace or a line break; write it without a trailing newline", d.cfg.Active, slot.SecretRef)
	}
	return key, nil
}

// InspectBuckety reports nothing: SendGrid has no resource for a
// sender of an authenticated domain.
func (d *Driver) InspectBuckety(ctx context.Context, name string) (registry.Inspection, error) {
	return registry.Inspection{}, d.cfg.ValidateResourceName(name)
}

// EnsureBuckety checks the name and that the active slot's key can be
// read, so that a Buckety is Ready only when accesses to it can be
// granted.
func (d *Driver) EnsureBuckety(ctx context.Context, req registry.EnsureRequest) error {
	if err := d.cfg.ValidateResourceName(req.Name); err != nil {
		return err
	}
	if err := mail.ValidateParameters(req.Parameters); err != nil {
		return err
	}
	_, err := d.activeKey(ctx)
	return err
}

// DeleteBuckety has nothing to delete.
func (d *Driver) DeleteBuckety(ctx context.Context, req registry.DeleteRequest) error { return nil }

// GrantAccess returns the sender, the region's endpoint and the
// active slot's key. The key is the cluster's, not the access's:
// Scoped is false, and status.principal is keys.<slot>.
//
// Secret keys: mailbox (resource-type key), endpoint, apiKey.
func (d *Driver) GrantAccess(ctx context.Context, req registry.GrantRequest) (registry.GrantResult, error) {
	if req.BySelector {
		return registry.GrantResult{}, mail.ErrNoSelector
	}
	if err := mail.ValidateAccess(registry.AccessRequest{Role: req.Role, Parameters: req.Parameters}); err != nil {
		return registry.GrantResult{}, err
	}
	if err := d.cfg.ValidateResourceName(req.BucketyName); err != nil {
		return registry.GrantResult{}, err
	}
	key, err := d.activeKey(ctx)
	if err != nil {
		return registry.GrantResult{}, err
	}
	return registry.GrantResult{
		SecretData: map[string][]byte{
			mail.KeyMailbox:  []byte(d.cfg.Mailbox(req.BucketyName)),
			mail.KeyEndpoint: []byte(Regions[d.cfg.Region]),
			mail.KeyAPIKey:   []byte(key),
		},
		SecretAnnotations: map[string]string{AnnotationKeySlot: d.cfg.Active},
		Principal:         "keys." + d.cfg.Active,
	}, nil
}

// RevokeAccess is a no-op: the key is the cluster's.
func (d *Driver) RevokeAccess(ctx context.Context, principal string) error { return nil }

// ValidateParameters accepts none (mail.ValidateParameters).
func (d *Driver) ValidateParameters(params map[string]string) error {
	return mail.ValidateParameters(params)
}

// ValidateUpdateParameters accepts none either.
func (d *Driver) ValidateUpdateParameters(oldParams, newParams map[string]string) error {
	return mail.ValidateParameters(newParams)
}

// ValidateAccessParameters accepts none.
func (d *Driver) ValidateAccessParameters(params map[string]string) error {
	return mail.ValidateAccess(registry.AccessRequest{Role: "Writer", Parameters: params})
}

// ValidateAccess (registry.ValidateAccess): Writer or ReadWrite, no
// parameters.
func (d *Driver) ValidateAccess(req registry.AccessRequest) error { return mail.ValidateAccess(req) }

// ValidateResourceName checks the resolved name as a local part.
func (d *Driver) ValidateResourceName(name string) error {
	return d.cfg.ValidateResourceName(name)
}
