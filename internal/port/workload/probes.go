package workload

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Startup probe timings retain the released default budget.
const (
	StartupProbeInitialDelaySeconds     int32 = 10
	StartupProbePeriodSeconds           int32 = 5
	DefaultStartupProbeFailureThreshold int32 = 60
)

// StartupProbeFailureThreshold resolves the optional startup probe budget.
func StartupProbeFailureThreshold(probes *api.ProbeConfig) int32 {
	if probes == nil || probes.Startup == nil || probes.Startup.FailureThreshold == 0 {
		return DefaultStartupProbeFailureThreshold
	}
	return probes.Startup.FailureThreshold
}

// StartupBudgetExtension preserves the existing lifecycle readiness margin when
// the startup budget is extended. Probe scheduling and initial delay stay fixed.
func StartupBudgetExtension(probes *api.ProbeConfig) time.Duration {
	additionalFailures := StartupProbeFailureThreshold(probes) - DefaultStartupProbeFailureThreshold
	return time.Duration(additionalFailures) * time.Duration(StartupProbePeriodSeconds) * time.Second
}

// PublishedProbes returns the startup budget on the accepted voter template.
// A later probe edit must not change a running upgrade.
func PublishedProbes(sts *appsv1.StatefulSet) *api.ProbeConfig {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == constants.ContainerBao && c.StartupProbe != nil {
			return &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: c.StartupProbe.FailureThreshold}}
		}
	}
	return nil
}

// ReadersMatchVoters checks the resolved image and startup budget that
// both pools must share before a voter can be replaced.
func ReadersMatchVoters(readers, voters *appsv1.StatefulSet) bool {
	target := OpenBaoContainerImage(&voters.Spec.Template.Spec)
	return target != "" && target == OpenBaoContainerImage(&readers.Spec.Template.Spec) &&
		StartupProbeFailureThreshold(PublishedProbes(voters)) == StartupProbeFailureThreshold(PublishedProbes(readers))
}
