package registry_test

import (
	"testing"

	"github.com/Yolean/buckety-controller/pkg/drivers/gcs"
	"github.com/Yolean/buckety-controller/pkg/drivers/kadm"
	"github.com/Yolean/buckety-controller/pkg/drivers/mailbridge"
	"github.com/Yolean/buckety-controller/pkg/drivers/mysql"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// Drivers whose revoked principal comes back from the Secret's
// password say so; a gcs service account key does not come back.
func TestRestoresFromSecret(t *testing.T) {
	for name, c := range map[string]struct {
		d    registry.Driver
		want bool
	}{
		"kadm":  {&kadm.Driver{}, true},
		"mysql": {&mysql.Driver{}, true},
		"gcs":   {&gcs.Driver{}, false},
		// an account comes back with the key the access's Secret holds
		"mailbridge": {&mailbridge.Driver{}, true},
	} {
		if got := registry.RestoresFromSecret(c.d); got != c.want {
			t.Errorf("%s: RestoresFromSecret %v, want %v", name, got, c.want)
		}
	}
}
