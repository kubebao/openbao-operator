package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

func (m *Manager) recordUpgradeCompletion(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *openbaov1alpha1.UpgradeProgress,
) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}

	progress := cluster.Status.Upgrade.DeepCopy()
	completedAt := metav1.Now()
	progress.CompletedAt = &completedAt
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		current := obj.Status.Upgrade
		if current == nil || current.CompletedAt != nil || obj.Generation != cluster.Generation ||
			!equality.Semantic.DeepEqual(current, observed) {
			return rollingAttemptChanged()
		}
		obj.Status.Upgrade = progress
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		return fmt.Errorf("failed to record rolling upgrade completion: %w", err)
	}
	if cluster.Status.Upgrade == nil || cluster.Status.Upgrade.ExecutionID != progress.ExecutionID ||
		cluster.Status.Upgrade.TargetVersion != progress.TargetVersion {
		return rollingAttemptChanged()
	}
	if cluster.Status.Upgrade.CompletedAt == nil {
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
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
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
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if expected == nil || obj.UID != cluster.UID || obj.Generation != cluster.Generation ||
			!equality.Semantic.DeepEqual(obj.Status.Upgrade, expected) ||
			(expected.CompletedAt != nil && obj.Status.CurrentVersion != expected.TargetVersion) {
			return rollingAttemptChanged()
		}
		if retry != "" {
			if legacyCleanupRetry(obj) != retry {
				return rollingAttemptChanged()
			}
			if err := (upgrade.RequestAcknowledgements{Retry: retry}).ApplyTo(cluster, obj); err != nil {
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
	sts := &appsv1.StatefulSet{}
	stsKey := types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      portworkload.StableVoterStatefulSetName(cluster),
	}
	if err := m.jobReader().Get(ctx, stsKey, sts); err != nil {
		return false, fmt.Errorf("failed to get StatefulSet while checking upgrade convergence: %w", err)
	}
	if !m.executionTemplateObserved(sts, cluster) {
		return false, nil
	}

	partition := int32(0)
	if sts.Spec.UpdateStrategy.RollingUpdate != nil && sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
		partition = *sts.Spec.UpdateStrategy.RollingUpdate.Partition
	}

	statefulSetRevisionsConverged := sts.Status.ReadyReplicas == cluster.Spec.Replicas &&
		sts.Status.UpdatedReplicas == cluster.Spec.Replicas &&
		sts.Status.CurrentRevision != "" &&
		sts.Status.CurrentRevision == sts.Status.UpdateRevision
	if statefulSetRevisionsConverged && partition != 0 && cluster.Status.Upgrade != nil && cluster.Status.Upgrade.CurrentPartition == 0 {
		logger.Info("Repairing stale StatefulSet partition before finalizing rolling upgrade",
			"partition", partition)
		if err := m.setStatefulSetPartition(ctx, cluster, 0); err != nil {
			return false, fmt.Errorf("failed to repair stale StatefulSet partition before finalization: %w", err)
		}
		return false, nil
	}

	rolloutComplete := statefulSetRevisionsConverged && partition == 0
	if !rolloutComplete {
		logger.Info("Waiting for StatefulSet convergence before finalizing rolling upgrade",
			"readyReplicas", sts.Status.ReadyReplicas,
			"updatedReplicas", sts.Status.UpdatedReplicas,
			"desiredReplicas", cluster.Spec.Replicas,
			"currentRevision", sts.Status.CurrentRevision,
			"updateRevision", sts.Status.UpdateRevision,
			"partition", partition)
		return false, nil
	}

	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return false, fmt.Errorf("failed to list cluster pods while checking upgrade convergence: %w", err)
	}
	if len(pods) != int(cluster.Spec.Replicas) {
		logger.Info("Waiting for expected number of pods before finalizing rolling upgrade",
			"foundPods", len(pods),
			"desiredReplicas", cluster.Spec.Replicas)
		return false, nil
	}

	for i := range pods {
		pod := &pods[i]
		if !isPodReady(pod) {
			logger.Info("Waiting for pod readiness before finalizing rolling upgrade", "pod", pod.Name, "phase", pod.Status.Phase)
			return false, nil
		}

		if pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.UpdateRevision {
			logger.Info("Waiting for pod revision convergence before finalizing rolling upgrade",
				"pod", pod.Name,
				"podRevision", pod.Labels[appsv1.StatefulSetRevisionLabel],
				"targetRevision", sts.Status.UpdateRevision)
			return false, nil
		}

		healthy, err := m.isPodHealthyForFinalization(ctx, logger, cluster, pod.Name)
		if err != nil {
			return false, err
		}
		if !healthy {
			return false, nil
		}
	}

	if err := m.checkRaftVoterRolloutForStatefulSet(ctx, logger, cluster, sts, "", false); err != nil {
		if errors.Is(err, errPartitionRetry) {
			logger.Info("Waiting for Raft catch-up before finalizing rolling upgrade", "reason", err.Error())
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (m *Manager) isPodHealthyForFinalization(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
	caCert, err := raftops.LoadClusterCACert(ctx, m.client, cluster)
	if err != nil {
		logger.V(1).Info("CA certificate not available yet while checking finalization health", "pod", podName, "error", err)
		return false, nil
	}

	apiClient, err := raftops.NewClusterPodClient(cluster, podName, caCert, m.clientFactory, raftops.ClusterPodClientOptions{})
	if err != nil {
		if operatorerrors.IsTransientConnection(err) {
			logger.V(1).Info("Transient connection error creating client while checking finalization health", "pod", podName, "error", err)
			return false, nil
		}
		return false, fmt.Errorf("failed to create OpenBao client for finalization health check on pod %s: %w", podName, err)
	}

	healthy, err := apiClient.IsHealthy(ctx)
	if err != nil {
		logger.V(1).Info("Health check error while finalizing rolling upgrade; will retry", "pod", podName, "error", err)
		return false, nil
	}
	if !healthy {
		logger.V(1).Info("Waiting for pod health before finalizing rolling upgrade", "pod", podName)
		return false, nil
	}

	return true, nil
}
