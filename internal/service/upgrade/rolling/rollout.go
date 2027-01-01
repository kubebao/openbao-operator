package rolling

import (
	"errors"
	"slices"

	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

var errRolloutRetry = errors.New("retry after observing the rolling upgrade")

// A brief API error or a lost reply does not fail an upgrade. The next pass
// reads the voters again before it repeats a write, because the write can have
// committed. The readiness deadline limits the retries.
func retryUpgradeStep(err error) bool {
	return errors.Is(err, errRolloutRetry) || operatorerrors.IsTransientKubernetesAPI(err) ||
		operatorerrors.IsInterruptedResponse(err)
}

// Use the replacement's own timestamps so a controller restart does not
// reset the interval. Report newly confirmed ordinals after the status write.
func recordVoterDurations(c *api.OpenBaoCluster, before *api.UpgradeProgress, result portworkload.VoterRollout) {
	for _, ordinal := range result.Completed {
		if ordinal < 0 || int(ordinal) >= len(result.Pods) || slices.Contains(before.CompletedPods, ordinal) {
			continue
		}
		pod := &result.Pods[ordinal]
		if pod.CreationTimestamp.IsZero() || pod.CreationTimestamp.Before(before.StartedAt) {
			continue
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				if elapsed := condition.LastTransitionTime.Sub(pod.CreationTimestamp.Time); elapsed >= 0 {
					metricsFor(c).RecordPodDuration(elapsed.Seconds(), pod.Name)
				}
				break
			}
		}
	}
}
