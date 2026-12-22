package mail

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// SecretTTL is how long a value read through SecretCache is used
// before it is read again, as the kadm driver caches its CA and the
// keycloak driver its snippets.
const SecretTTL = time.Minute

// SecretCache reads Secret keys through the controller's uncached
// reader and keeps each value for SecretTTL. Failures are not kept:
// the next call reads again. The zero value is ready once Use has
// been called.
type SecretCache struct {
	mu      sync.Mutex
	read    registry.SecretReader
	entries map[SecretRef]cached
	// now is time.Now, replaceable in tests.
	now func() time.Time
}

type cached struct {
	value []byte
	at    time.Time
}

// Use sets the reader (registry.UseSecretReader).
func (c *SecretCache) Use(r registry.SecretReader) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.read = r
}

// Value returns the key ref names, which must be present and
// non-empty.
func (c *SecretCache) Value(ctx context.Context, ref SecretRef) ([]byte, error) {
	c.mu.Lock()
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if e, ok := c.entries[ref]; ok && now().Sub(e.at) < SecretTTL {
		c.mu.Unlock()
		return e.value, nil
	}
	read := c.read
	c.mu.Unlock()
	if read == nil {
		return nil, errors.New("no Secret reader: the controller hands one to the driver at startup")
	}
	data, err := read(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("read secret %s: %w", ref, err)
	}
	v := data[ref.Key]
	if len(v) == 0 {
		return nil, fmt.Errorf("secret %s has no key %q, or it is empty", ref, ref.Key)
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[SecretRef]cached{}
	}
	c.entries[ref] = cached{value: v, at: now()}
	c.mu.Unlock()
	return v, nil
}
