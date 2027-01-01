package workload

import (
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// PublicServiceRequired includes the backend shared by Ingress and Gateway.
// A restored cluster only exposes a Service when the administrator requests it.
func PublicServiceRequired(c *api.OpenBaoCluster) bool {
	return c.Spec.Service != nil || (c.Annotations[constants.AnnotationRestoreOrigin] == "" &&
		((c.Spec.Ingress != nil && c.Spec.Ingress.Enabled) || (c.Spec.Gateway != nil && c.Spec.Gateway.Enabled)))
}

// ACMEChallengeRequired reports whether the ACME client needs a challenge endpoint.
func ACMEChallengeRequired(c *api.OpenBaoCluster) bool {
	tls := &c.Spec.TLS
	return tls.Enabled && tls.Mode == api.TLSModeACME && tls.ACME != nil
}

// RevisionService identifies an endpoint to check before accepting a handoff.
type RevisionService struct {
	Name     string
	Required bool
}

// RevisionServices lists the endpoints that must select the serving voters.
func RevisionServices(c *api.OpenBaoCluster) [2]RevisionService {
	return [2]RevisionService{
		{resourceidentity.PublicServiceName(c), PublicServiceRequired(c)},
		{resourceidentity.ACMEServiceName(c), ACMEChallengeRequired(c)},
	}
}

// MetricsSettings describes the scrape resources and listener for one cluster.
// ListenerPort is zero when scraping uses the API listener or metrics are off.
type MetricsSettings struct {
	Enabled                      bool
	AllNodes                     bool
	ServiceMonitorEnabled        bool
	ListenerPort                 int32
	UnauthenticatedMetricsAccess bool
}

// MetricsFor applies the profile defaults before the listener overrides.
func MetricsFor(c *api.OpenBaoCluster) MetricsSettings {
	if c == nil || c.Spec.Observability == nil || c.Spec.Observability.Metrics == nil {
		return MetricsSettings{}
	}
	metrics := c.Spec.Observability.Metrics
	if !metrics.Enabled {
		return MetricsSettings{}
	}

	// Only the exact API value opts in to scraping standby nodes.
	settings := MetricsSettings{
		Enabled:               true,
		AllNodes:              metrics.ScrapeProfile == "AllNodes",
		ServiceMonitorEnabled: metrics.ServiceMonitor == nil || metrics.ServiceMonitor.Enabled,
	}
	listener := ptr.Deref(metrics.MetricsOnlyListener, api.MetricsOnlyListenerConfig{})
	if !ptr.Deref(listener.Enabled, settings.AllNodes) {
		return settings
	}

	settings.ListenerPort = constants.PortMetrics
	if listener.Port > 0 {
		settings.ListenerPort = listener.Port
	}
	settings.UnauthenticatedMetricsAccess = ptr.Deref(listener.UnauthenticatedMetricsAccess, settings.AllNodes)
	return settings
}
