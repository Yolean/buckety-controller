package keycloak

import (
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// featuresImported counts the feature imports into realms that
// existed before the pass (registry.Change FeatureImported): a
// feature newly listed, or a resource it defines deleted out of band.
// Imports at realm creation are not counted. Registered with
// controller-runtime's registry, which is what --metrics-addr serves.
var featuresImported = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "buckety_keycloak_features_imported_total",
	Help: "Feature snippets the keycloak driver imported into an existing realm because something the feature defines was missing.",
}, []string{"namespace", "buckety", "realm"})

func init() {
	crmetrics.Registry.MustRegister(featuresImported)
}

// ForgetBuckety (registry.ForgetBuckety) drops the series of a
// Buckety that no longer exists.
func (d *Driver) ForgetBuckety(namespace, name string) {
	featuresImported.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "buckety": name})
}
