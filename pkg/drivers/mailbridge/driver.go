// Package mailbridge is the mailbridge driver of the mail family
// (docs/mail.md): a Buckety is a sender, <resolved name>@<domain>,
// and a BucketyAccess is an account at a mailbridge, with a key of
// its own that may send only as that sender.
//
// The bridge reads its accounts from a file mounted from a Secret
// and reloads it when it changes. The driver writes that Secret:
// grant adds or updates the access's entry (its id, the SHA-256 of
// its key, the sender), revoke removes it. The key itself is only
// in the access's Secret. Entries the driver did not make (a
// platform's static accounts) are kept as they are.
package mailbridge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Yolean/buckety-controller/pkg/drivers/mail"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// DriverName matches backends[].driver in buckety-controller.yaml.
const DriverName = "mailbridge"

// version is the driver SemVer. Injected at build time via
//
//	-ldflags '-X github.com/Yolean/buckety-controller/pkg/drivers/mailbridge.version=0.1.0'
//
// per SPEC Driver versioning. Default keeps tests building.
var version = "0.1.0"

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

// Driver implements registry.Driver for mailbridge.
type Driver struct {
	cfg     *Config
	secrets mail.SecretCache
	read    registry.SecretReader
	update  registry.SecretUpdater
	// mu serializes the driver's read-modify-write of the accounts
	// Secret within the process; SecretUpdater's conflict retry
	// covers other writers.
	mu sync.Mutex
}

func (d *Driver) Name() string    { return DriverName }
func (d *Driver) Version() string { return version }

// UseSecretReader receives the controller's uncached Secret reader,
// through which the accounts Secret is inspected and caSecretRef is
// read.
func (d *Driver) UseSecretReader(r registry.SecretReader) {
	d.read = r
	d.secrets.Use(r)
}

// UseSecretUpdater receives the writer of the accounts Secret.
func (d *Driver) UseSecretUpdater(u registry.SecretUpdater) { d.update = u }

// RestoresFromSecret (registry.RestoresFromSecret): a revoked
// account comes back with the key the access's Secret still holds.
func (d *Driver) RestoresFromSecret() bool { return true }

// keyRE is a key the driver makes: 32 random bytes, base64url without
// padding. A Secret's apiKey of another shape is replaced.
var keyRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func newKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// accountID is the access's account id at the bridge, which it logs
// and labels metrics with: <namespace>/<name> of the BucketyAccess.
func accountID(namespace, name string) string { return namespace + "/" + name }

// modify applies f to the parsed accounts file in the accounts
// Secret, and writes the file back when f reports a change. A
// missing Secret or key is an empty file, which is written when
// create is set even if f changes nothing.
func (d *Driver) modify(ctx context.Context, create bool, f func(*accountsFile) (bool, error)) error {
	if d.update == nil {
		return errors.New("mailbridge: no Secret writer: the controller hands one to the driver at startup")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ref := d.cfg.AccountsSecretRef
	err := d.update(ctx, ref.Namespace, ref.Name, func(data map[string][]byte) (bool, error) {
		file, err := parseAccounts(data[ref.Key])
		if err != nil {
			return false, err
		}
		_, present := data[ref.Key]
		changed, err := f(file)
		if err != nil || (!changed && (present || !create)) {
			return false, err
		}
		data[ref.Key] = file.marshal()
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("mailbridge: accounts Secret %s: %w", ref, err)
	}
	return nil
}

// InspectBuckety reports the sender as existing when an entry of the
// accounts file lists it: another Buckety resolving to the same
// address, or a platform's static account for it. Such a sender is
// never empty, so the default adoption policy refuses it
// (BackendResourceExists) instead of handing a second workload a key
// for the same address.
func (d *Driver) InspectBuckety(ctx context.Context, name string) (registry.Inspection, error) {
	if err := d.cfg.ValidateResourceName(name); err != nil {
		return registry.Inspection{}, err
	}
	if d.read == nil {
		return registry.Inspection{}, errors.New("mailbridge: no Secret reader: the controller hands one to the driver at startup")
	}
	ref := d.cfg.AccountsSecretRef
	data, err := d.read(ctx, ref.Namespace, ref.Name)
	if apierrors.IsNotFound(err) {
		return registry.Inspection{}, nil
	}
	if err != nil {
		return registry.Inspection{}, fmt.Errorf("mailbridge: read accounts Secret %s: %w", ref, err)
	}
	file, err := parseAccounts(data[ref.Key])
	if err != nil {
		return registry.Inspection{}, fmt.Errorf("mailbridge: accounts Secret %s: %w", ref, err)
	}
	if file.hasSender(d.cfg.Mailbox(name)) {
		return registry.Inspection{Exists: true, Empty: false}, nil
	}
	return registry.Inspection{}, nil
}

// EnsureBuckety checks the name and that the accounts Secret holds a
// file the bridge accepts, creating the Secret, or its key, with no
// accounts when it is missing: a sender has nothing at the bridge
// until an access is granted.
func (d *Driver) EnsureBuckety(ctx context.Context, req registry.EnsureRequest) error {
	if err := d.cfg.ValidateResourceName(req.Name); err != nil {
		return err
	}
	if err := mail.ValidateParameters(req.Parameters); err != nil {
		return err
	}
	return d.modify(ctx, true, func(*accountsFile) (bool, error) { return false, nil })
}

// DeleteBuckety has nothing to delete: a sender exists at the bridge only as its accesses'
// entries, which revoke removes; other Bucketies on the same address keep theirs.
func (d *Driver) DeleteBuckety(ctx context.Context, req registry.DeleteRequest) error { return nil }

// GrantAccess makes or keeps the access's account: the key in the
// access's Secret when it has one of the driver's shape, else a new
// one; its hash and the sender in the accounts file under the
// access's id.
//
// Secret keys: mailbox (resource-type key), endpoint, apiKey, and
// ca.crt with caSecretRef.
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
	mailbox := d.cfg.Mailbox(req.BucketyName)
	key, minted := string(req.ExistingSecretData[mail.KeyAPIKey]), false
	if !keyRE.MatchString(key) {
		k, err := newKey()
		if err != nil {
			return registry.GrantResult{}, fmt.Errorf("mailbridge: generate a key: %w", err)
		}
		key, minted = k, true
	}
	id := accountID(req.AccessNamespace, req.AccessName)
	hash := hashKey(key)
	if err := d.modify(ctx, true, func(f *accountsFile) (bool, error) {
		return f.upsert(id, hash, []string{mailbox})
	}); err != nil {
		return registry.GrantResult{}, err
	}
	data := map[string][]byte{
		mail.KeyMailbox:  []byte(mailbox),
		mail.KeyEndpoint: []byte(d.cfg.Endpoint),
		mail.KeyAPIKey:   []byte(key),
	}
	if d.cfg.CASecretRef != nil {
		ca, err := d.secrets.Value(ctx, *d.cfg.CASecretRef)
		if err != nil {
			return registry.GrantResult{}, fmt.Errorf("mailbridge: caSecretRef: %w", err)
		}
		data[mail.KeyCA] = ca
	}
	return registry.GrantResult{
		SecretData: data,
		Principal:  id,
		Scoped:     true,
		Revocable:  true,
		Minted:     minted,
	}, nil
}

// RevokeAccess removes the account; the bridge refuses its key from
// its next reload on. Idempotent: an account that is not there is
// revoked.
func (d *Driver) RevokeAccess(ctx context.Context, principal string) error {
	if principal == "" {
		return nil
	}
	return d.modify(ctx, false, func(f *accountsFile) (bool, error) {
		return f.remove(principal), nil
	})
}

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
