package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// currentLeaderPodByLabel returns the current leader from pod labels, if the
// label state is unambiguous.
func (m *Manager) currentLeaderPodByLabel(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return "", fmt.Errorf("failed to list pods: %w", err)
	}

	leader, _, err := raftops.FindLeaderPodByLabel(pods)
	return leader, err
}

// stepDownLeader advances the level-triggered leader step-down flow and lets
// the caller decide when to requeue.
func (m *Manager) stepDownLeader(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod, metrics *upgrade.Metrics,
) (bool, error) {
	if cluster.Status.Upgrade == nil {
		return false, fmt.Errorf("upgrade state is nil")
	}
	if cluster.Status.Upgrade.ExecutionID == "" && (cluster.Status.Upgrade.StartedAt == nil || cluster.Status.Upgrade.StartedAt.IsZero()) {
		return false, fmt.Errorf("legacy rolling upgrade has no start time; set %s to a new value to retry", upgrade.RequestRetryFieldPath)
	}

	stepDownJob, settled, err := m.observeStepDown(ctx, cluster, target.Name, metrics)
	if err != nil || !settled {
		return false, err
	}
	if stepDownJob == nil {
		return m.startStepDown(ctx, logger, cluster, sts, target, metrics)
	}
	if kube.JobTerminalCondition(stepDownJob) == batchv1.JobFailed {
		metrics.IncrementStepDownFailures()
		return false, fmt.Errorf("step-down Job %s failed", stepDownJob.Name)
	}

	transferred, err := m.confirmStepDown(ctx, logger, cluster, target.Name, stepDownJob, metrics)
	if err != nil || !transferred {
		return false, err
	}
	logger.Info("Leadership transferred successfully", "previousLeader", target.Name)
	core.SetStepDownPerformed(&cluster.Status)
	logging.LogAuditEvent(logger, logging.EventStepDownCompleted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"pod":               target.Name,
	})
	return true, nil
}

func (m *Manager) startStepDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod, metrics *upgrade.Metrics,
) (bool, error) {
	podName := target.Name
	targetIsLeader, err := raftops.IsClusterPodLeader(ctx, m.client, m.clientFactory, cluster, podName, raftops.ClusterPodClientOptions{})
	if err != nil {
		logger.V(1).Info("Unable to confirm target pod leadership before step-down; will retry", "pod", podName, "error", err)
		return false, nil // Requeue
	}
	if !targetIsLeader {
		logger.V(1).Info("Skipping leader step-down because target pod is not leader", "pod", podName)
		return true, nil
	}

	jobs := upgrade.ExecutorJobs{Client: m.client, Reader: m.jobReader(), Scheme: m.scheme, ClientConfig: m.clientConfig, Verifier: m.operatorImageVerifier, Platform: m.Platform}
	beforeCreate := func(ctx context.Context) error {
		// The leadership probe can outlive the observed Pod or publication.
		// Check authority again before handing this voter to an executor.
		if err := m.checkReplacement(ctx, cluster, sts); err != nil {
			return err
		}
		live, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
		if err != nil {
			return err
		}
		if live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion {
			return fmt.Errorf("%w: voter publication changed during leader check", errPartitionRetry)
		}
		current, err := resourceapply.ReadVoter(ctx, m.jobReader(), live, podName)
		if err != nil {
			return fmt.Errorf("%w: recheck step-down target: %w", errPartitionRetry, err)
		}
		if current.UID != target.UID || current.ResourceVersion != target.ResourceVersion || current.DeletionTimestamp != nil {
			return fmt.Errorf("%w: voter %s changed during leader check", errPartitionRetry, podName)
		}
		metrics.IncrementStepDownTotal()

		logging.LogAuditEvent(logger, logging.EventStepDownStarted, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"pod":               podName,
			"target_version":    cluster.Status.Upgrade.TargetVersion,
			"from_version":      cluster.Status.Upgrade.FromVersion,
		})
		return nil
	}
	_, err = jobs.Ensure(ctx, logger, cluster, upgrade.ExecutorActionRollingStepDownLeader, upgrade.RollingStepDownRunID(cluster, podName),
		portworkload.StableVoterRevision(cluster), "", beforeCreate)
	if err != nil {
		return false, fmt.Errorf("failed to ensure step-down Job: %w", err)
	}
	return false, nil
}

func (m *Manager) confirmStepDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	podName string, stepDownJob *batchv1.Job, metrics *upgrade.Metrics,
) (bool, error) {
	// Job succeeded - check if the pod we're about to restart is no longer leader.
	pod := &corev1.Pod{}
	if err := m.jobReader().Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      podName,
	}, pod); err != nil {
		logger.V(1).Info("Error getting pod after step-down", "error", err)
		return false, nil // Requeue
	}

	stillLeader, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
	if err != nil {
		logger.V(1).Info("Invalid OpenBao leader label value after step-down", "error", err)
		return false, nil // Requeue
	}

	if present && !stillLeader {
		return true, nil
	}

	// Labels can lag behind reality; confirm leadership via the OpenBao API.
	caCert, err := raftops.LoadClusterCACert(ctx, m.client, cluster)
	if err != nil {
		logger.V(1).Info("CA certificate not available yet while checking leader transfer", "error", err)
		return false, nil // Requeue
	}

	apiClient, err := raftops.NewClusterPodClient(cluster, podName, caCert, m.clientFactory, raftops.ClusterPodClientOptions{})
	if err != nil {
		if operatorerrors.IsTransientConnection(err) {
			logger.V(1).Info("Transient connection error creating client while checking leader transfer", "error", err)
			return false, nil // Requeue
		}
		return false, fmt.Errorf("failed to create OpenBao client while checking leader transfer: %w", err)
	}

	isLeader, err := apiClient.IsLeader(ctx)
	if err != nil {
		logger.V(1).Info("Leader check failed after step-down; will retry", "pod", podName, "error", err)
		return false, nil // Requeue
	}
	if !isLeader {
		return true, nil
	}

	// A succeeded step-down Job that still leaves the target pod as leader should
	// not be retried forever. If the target remains leader beyond the timeout
	// window, fail the upgrade and require an explicit retry after operator/user
	// intervention.
	if !stepDownJob.CreationTimestamp.IsZero() {
		if err := failUpgradeIfTimestampTimeout(cluster, &stepDownJob.CreationTimestamp, stepDownTimeout(podName)); err != nil {
			metrics.IncrementStepDownFailures()
			return false, err
		}
	}

	logger.V(1).Info("Waiting for leadership transfer", "pod", podName)
	return false, nil // Requeue
}

func rollingStepDownJobName(cluster *openbaov1alpha1.OpenBaoCluster, podName string) string {
	if cluster == nil {
		return ""
	}
	return upgrade.ExecutorJobName(
		cluster.Name,
		upgrade.ExecutorActionRollingStepDownLeader,
		upgrade.RollingStepDownRunID(cluster, podName),
		portworkload.StableVoterRevision(cluster),
		"",
	)
}
