package admission

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var admissionDependenciesReady atomic.Bool

// AdmissionDependenciesReady reports whether required admission dependencies were last observed as ready.
func AdmissionDependenciesReady() bool {
	return admissionDependenciesReady.Load()
}

var admissionDependenciesReadyGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "openbao",
		Name:      "admission_dependencies_ready",
		Help:      "Whether required admission policy dependencies are installed and correctly bound (1 = ready, 0 = not ready)",
	},
)

func init() {
	metrics.Registry.MustRegister(admissionDependenciesReadyGauge)
}

// SetAdmissionDependenciesReady publishes the latest observation for callers and metrics.
func SetAdmissionDependenciesReady(ready bool) {
	admissionDependenciesReady.Store(ready)
	if ready {
		admissionDependenciesReadyGauge.Set(1)
		return
	}
	admissionDependenciesReadyGauge.Set(0)
}
