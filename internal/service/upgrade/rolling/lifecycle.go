package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// commitProgress publishes the operator-facing result in the same write as
// the checkpoint. Retry the projection against the writer's fresh read.
func (m *Manager) commitProgress(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, mutate func(*openbaov1alpha1.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
	return m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		before := obj.Status.Upgrade.DeepCopy()
		if err := mutate(obj); err != nil {
			return err
		}
		upgrade.ReportRolling(&obj.Status, before)
		return nil
	}, policy)
}

func (m *Manager) recordUpgradeCompletion(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *openbaov1alpha1.UpgradeProgress,
) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}

	progress := cluster.Status.Upgrade.DeepCopy()
	if progress.CompletedAt == nil {
		completedAt := metav1.Now()
		progress.CompletedAt = &completedAt
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		current := obj.Status.Upgrade
		if current == nil || progress.TargetVersion == "" || obj.Generation != cluster.Generation ||
			obj.Status.CurrentVersion != cluster.Status.CurrentVersion ||
			!equality.Semantic.DeepEqual(current, observed) {
			return rollingAttemptChanged()
		}
		obj.Status.Upgrade = progress
		obj.Status.CurrentVersion = progress.TargetVersion
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		return fmt.Errorf("failed to record rolling upgrade completion: %w", err)
	}
	if cluster.Status.Upgrade == nil || cluster.Status.Upgrade.ExecutionID != progress.ExecutionID ||
		cluster.Status.Upgrade.TargetVersion != progress.TargetVersion {
		return rollingAttemptChanged()
	}
	if cluster.Status.Upgrade.CompletedAt == nil || cluster.Status.CurrentVersion != progress.TargetVersion {
		return fmt.Errorf("rolling upgrade completion checkpoint was not persisted; install the matching OpenBaoCluster CRD")
	}
	return nil
}

var errFailureAlreadySaved = errors.New("rolling failure checkpoint already saved")

// Only start may create a checkpoint. Recheck the entire observed checkpoint
// on every write attempt, including advances within the same execution.
func (m *Manager) patchUpgradeStatus(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *openbaov1alpha1.UpgradeProgress,
) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}

	var attempted bool
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if observed == nil || obj.Status.Upgrade == nil || cluster.Status.Upgrade == nil ||
			cluster.Status.Upgrade.ExecutionID != observed.ExecutionID {
			return rollingAttemptChanged()
		}
		// A replay of a committed apply can return a conflict. The retry's
		// fresh read can confirm the failure without another write.
		if attempted && sameFailureCheckpoint(cluster, obj) {
			return errFailureAlreadySaved
		}
		if equality.Semantic.DeepEqual(obj.Status.Upgrade, cluster.Status.Upgrade) {
			return nil
		}
		if !equality.Semantic.DeepEqual(obj.Status.Upgrade, observed) {
			return rollingAttemptChanged()
		}
		attempted = true
		obj.Status.Upgrade = cluster.Status.Upgrade
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		if errors.Is(err, errFailureAlreadySaved) {
			return nil
		}
		return fmt.Errorf("failed to apply adminops status plane for rolling upgrade status: %w", err)
	}

	return nil
}

// A legacy cleanup request stays pending until the same write retires its
// checkpoint. A changed target starts separately, and completion never restarts.
func (m *Manager) clearRetiredUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, retry string) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	expected := cluster.Status.Upgrade.DeepCopy()
	// Completion and cancellation bypass snapshot preparation. Retain the
	// association before the queued upgrade can claim a generation-only Job.
	if err := m.bindRecordedSnapshot(ctx, cluster); err != nil {
		return err
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if !canRetireUpgrade(cluster, obj, expected) {
			return rollingAttemptChanged()
		}
		if retry != "" {
			if legacyCleanupRetry(obj) != retry {
				return rollingAttemptChanged()
			}
			if err := (upgrade.RequestAcknowledgements{Retry: retry}).ApplyTo(cluster.Status.UpgradeRequests, &obj.Status); err != nil {
				return rollingAttemptChanged()
			}
		}
		core.ClearUpgrade(&obj.Status)
		return nil
	}, adminops.PatchRollingCheckpoint); err != nil {
		return fmt.Errorf("failed to clear retired rolling upgrade: %w", err)
	}
	if cluster.Status.Upgrade != nil || (retry != "" && !retryAcknowledged(cluster, retry)) {
		return rollingAttemptChanged()
	}
	return nil
}

func canRetireUpgrade(cluster, live *openbaov1alpha1.OpenBaoCluster, expected *openbaov1alpha1.UpgradeProgress) bool {
	return expected != nil && live.UID == cluster.UID && live.Generation == cluster.Generation &&
		equality.Semantic.DeepEqual(live.Status.Upgrade, expected) &&
		(expected.CompletedAt == nil || live.Status.CurrentVersion == expected.TargetVersion)
}

func rollingAttemptChanged() error {
	return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("rolling upgrade attempt changed; reconcile current progress before continuing"))
}

func (m *Manager) failUnpersistedExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	cause := fmt.Errorf("rolling execution identity was not persisted; install the matching OpenBaoCluster CRD and submit a new retry request")
	observed := cluster.Status.Upgrade.DeepCopy()
	core.SetUpgradeFailed(&cluster.Status, upgrade.ReasonUpgradeFailed, cause.Error())
	if err := m.patchUpgradeStatus(ctx, cluster, observed); err != nil {
		return fmt.Errorf("%w: failed to hold rolling upgrade: %w", cause, err)
	}
	return cause
}

func (m *Manager) waitForFinalizationConverged(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if err := failUpgradeIfStartedTimeout(cluster, podHealthTimeout("voter rollout", cluster)); err != nil {
		return false, err
	}
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return false, err
	}
	if !m.executionTemplateObserved(sts, cluster) || !poolConverged(sts, cluster.Spec.Replicas) {
		logger.Info("Waiting for the published StatefulSet to converge before finalizing the rolling upgrade",
			"readyReplicas", sts.Status.ReadyReplicas, "updatedReplicas", sts.Status.UpdatedReplicas,
			"desiredReplicas", cluster.Spec.Replicas, "currentRevision", sts.Status.CurrentRevision, "updateRevision", sts.Status.UpdateRevision)
		return false, nil
	}
	partition := portworkload.VoterPartition(sts)
	if partition != 0 && (cluster.Status.Upgrade == nil || cluster.Status.Upgrade.CurrentPartition != 0) {
		return false, nil
	}
	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return false, fmt.Errorf("failed to list cluster pods while checking upgrade convergence: %w", err)
	}
	if ready, err := m.poolHealthy(ctx, logger, cluster, sts, pods); err != nil || !ready {
		return false, err
	}

	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, nil, false); err != nil {
		if errors.Is(err, errPartitionRetry) {
			logger.Info("Waiting for Raft catch-up before finalizing rolling upgrade", "reason", err.Error())
			return false, nil
		}
		return false, err
	}
	// A stale partition may remain after the final checkpoint. Repair it
	// only after the same convergence and health checks as completion.
	if partition != 0 {
		logger.Info("Releasing a stale partition after voter convergence", "partition", partition)
		return false, m.releaseUpgradeVoter(ctx, cluster, sts, 0)
	}
	return true, nil
}

func (m *Manager) podHealthy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
	caCert, err := raftops.LoadClusterCACert(ctx, m.client, cluster)
	if err != nil {
		logger.V(1).Info("CA certificate not available yet while checking Pod health", "pod", podName, "error", err)
		return false, nil
	}

	apiClient, err := raftops.NewClusterPodClient(cluster, podName, caCert, m.clientFactory, raftops.ClusterPodClientOptions{})
	if err != nil {
		if operatorerrors.IsTransientConnection(err) {
			logger.V(1).Info("Transient connection error creating client while checking Pod health", "pod", podName, "error", err)
			return false, nil
		}
		return false, fmt.Errorf("failed to create OpenBao client for health check on pod %s: %w", podName, err)
	}

	healthy, err := apiClient.IsHealthy(ctx)
	if err != nil {
		logger.V(1).Info("Health check error for voter", "pod", podName, "error", err)
		return false, nil
	}
	if !healthy {
		logger.V(1).Info("Waiting for pod health on voter", "pod", podName)
		return false, nil
	}

	return true, nil
}
