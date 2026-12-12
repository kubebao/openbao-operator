package rolling

import (
	"errors"
	"fmt"
	"math"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

type upgradeTimeoutSpec struct {
	Deadline time.Duration
	Reason   string
	Message  string
	Error    string
}

func failUpgradeIfStartedTimeout(cluster *openbaov1alpha1.OpenBaoCluster, timeout upgradeTimeoutSpec) error {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return nil
	}
	return failUpgradeIfTimestampTimeout(cluster, cluster.Status.Upgrade.StartedAt, timeout)
}

func failUpgradeIfTimestampTimeout(cluster *openbaov1alpha1.OpenBaoCluster, startedAt *metav1.Time, timeout upgradeTimeoutSpec) error {
	if startedAt == nil {
		return nil
	}
	if time.Since(startedAt.Time) <= timeout.Deadline {
		return nil
	}

	core.SetUpgradeFailed(&cluster.Status, timeout.Reason, timeout.Message)
	return errors.New(timeout.Error)
}

const maxReadinessSeconds = int64((time.Duration(math.MaxInt64) - upgrade.DefaultHealthCheckTimeout) / time.Second)

// Read the accepted budget before resume validation, even if the StatefulSet
// is temporarily unavailable. A pending probe edit cannot change the deadline.
func rollingReadinessDeadline(cluster *openbaov1alpha1.OpenBaoCluster) time.Duration {
	if cluster == nil {
		return upgrade.DefaultPodReadyTimeout
	}
	if progress := cluster.Status.Upgrade; progress != nil {
		if attempt, ok := parseRollingAttempt(progress.ExecutionID); ok {
			return time.Duration(attempt.ReadinessSeconds) * time.Second
		}
	}
	return readinessDeadline(cluster, cluster.Spec.Probes)
}

func publishedReadinessDeadline(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) time.Duration {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == constants.ContainerBao && c.StartupProbe != nil {
			return readinessDeadline(cluster, &openbaov1alpha1.ProbeConfig{
				Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: c.StartupProbe.FailureThreshold},
			})
		}
	}
	return upgrade.DefaultPodReadyTimeout
}

// The deadline starts with the upgrade. Longer budgets cover sequential restarts.
func readinessDeadline(cluster *openbaov1alpha1.OpenBaoCluster, probes *openbaov1alpha1.ProbeConfig) time.Duration {
	extension := portworkload.StartupBudgetExtension(probes)
	if extension <= 0 {
		return upgrade.DefaultPodReadyTimeout
	}
	seconds := int64((upgrade.DefaultPodReadyTimeout + extension) / time.Second)
	pods := max(int64(1), int64(cluster.Spec.Replicas))
	if cluster.Spec.ReadReplicas != nil {
		pods += max(int64(0), int64(cluster.Spec.ReadReplicas.Replicas))
	}
	seconds *= pods
	// Saturate before converting seconds to nanoseconds for an oversized spec.
	return time.Duration(min(seconds, maxReadinessSeconds)) * time.Second
}

func podRevisionTimeout(podName string, cluster *openbaov1alpha1.OpenBaoCluster) upgradeTimeoutSpec {
	deadline := rollingReadinessDeadline(cluster)
	return upgradeTimeoutSpec{
		Deadline: deadline,
		Reason:   upgrade.ReasonPodNotReady,
		Message:  fmt.Sprintf(upgrade.MessagePodNotReady, podName, deadline),
		Error:    fmt.Sprintf("pod %s did not roll to update revision within %v", podName, deadline),
	}
}

func podReadyTimeout(podName string, cluster *openbaov1alpha1.OpenBaoCluster) upgradeTimeoutSpec {
	deadline := rollingReadinessDeadline(cluster)
	return upgradeTimeoutSpec{
		Deadline: deadline,
		Reason:   upgrade.ReasonPodNotReady,
		Message:  fmt.Sprintf(upgrade.MessagePodNotReady, podName, deadline),
		Error:    fmt.Sprintf("pod %s did not become ready within %v", podName, deadline),
	}
}

func podHealthTimeout(podName string, cluster *openbaov1alpha1.OpenBaoCluster) upgradeTimeoutSpec {
	deadline := rollingReadinessDeadline(cluster) + upgrade.DefaultHealthCheckTimeout
	return upgradeTimeoutSpec{
		Deadline: deadline,
		Reason:   upgrade.ReasonHealthCheckFailed,
		Message:  fmt.Sprintf(upgrade.MessageHealthCheckFailed, podName, "timeout"),
		Error:    fmt.Sprintf("OpenBao health check timeout for pod %s after %v", podName, deadline),
	}
}

func stepDownTimeout(podName string) upgradeTimeoutSpec {
	return upgradeTimeoutSpec{
		Deadline: upgrade.DefaultStepDownTimeout,
		Reason:   upgrade.ReasonStepDownTimeout,
		Message:  fmt.Sprintf(upgrade.MessageStepDownTimeout, podName),
		Error:    fmt.Sprintf("step-down timeout for pod %s: exceeded %v", podName, upgrade.DefaultStepDownTimeout),
	}
}
