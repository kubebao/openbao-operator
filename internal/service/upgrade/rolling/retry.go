package rolling

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

var errRetrySnapshotPending = errors.New("waiting for pre-upgrade snapshot before retry")

// prepareFailedUpgradeRetry executes a retry selected by decideUpgrade.
// Lock acquisition only refreshes lock status, so the decision and captured
// request still describe the same observed upgrade when preparation starts.
func (m *Manager) prepareFailedUpgradeRetry(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, retryRequest string) error {
	logger.Info("Preparing retry for failed rolling upgrade",
		"retryRequest", retryRequest,
		"targetVersion", cluster.Status.Upgrade.TargetVersion,
		"currentPartition", cluster.Status.Upgrade.CurrentPartition)
	m.emitNormalEvent(cluster, upgrade.ReasonRollingRetryRequested, "Rolling upgrade retry requested for target version %s", cluster.Status.Upgrade.TargetVersion)

	if err := m.retireStepDownJobs(ctx, logger, cluster, upgradeRetry); err != nil {
		return err
	}
	// Reset can switch to OnDelete and replace voters. Check for a newly
	// requested snapshot while the original partition still proves whether
	// the first voter has been released.
	if portworkload.VersionPrefixDiffers(cluster) {
		name, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
		if err != nil {
			return err
		}
		if !ready {
			return errRetrySnapshotPending
		}
		if err := m.recordResumedSnapshot(ctx, cluster, name); err != nil {
			return err
		}
	}
	if err := m.resetRolloutPodsForRetry(ctx, logger, cluster); err != nil {
		return err
	}

	if err := m.patchRetryStatusSSA(ctx, cluster, retryRequest); err != nil {
		return fmt.Errorf("failed to clear failed upgrade state for retry: %w", err)
	}
	if cluster.Status.Upgrade == nil {
		return nil
	}
	logger.Info("Cleared failed rolling upgrade state and resumed upgrade")
	m.emitNormalEvent(cluster, upgrade.ReasonRollingRetryAccepted, "Rolling upgrade retry accepted for target version %s", cluster.Status.Upgrade.TargetVersion)
	return nil
}

func (m *Manager) patchRetryStatusSSA(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, retryRequest string) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	expected := cluster.Status.Upgrade.DeepCopy()
	executionID := string(uuid.NewUUID())

	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.Status.UpgradeRequests != nil && obj.Status.UpgradeRequests.LastHandledRetry == retryRequest {
			return nil
		}
		if !equality.Semantic.DeepEqual(obj.Status.Upgrade, expected) ||
			(expected != nil && obj.Spec.Version != expected.TargetVersion) {
			return rollingAttemptChanged()
		}
		if obj.Status.Upgrade == nil {
			upgrade.MarkRetryRequestHandled(&obj.Status, retryRequest)
			return nil
		}
		clearUpgradeFailureForRetry(obj)
		obj.Status.Upgrade.ExecutionID = executionID
		upgrade.MarkRetryRequestHandled(&obj.Status, retryRequest)
		return nil
	}, adminops.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply cleared retry status: %w", err)
	}
	if expected != nil && cluster.Status.Upgrade == nil {
		return rollingAttemptChanged()
	}
	if expected != nil && cluster.Status.Upgrade.ExecutionID == "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if retryFailureFieldsRemain(cluster) {
		return fmt.Errorf("failed to clear failed rolling-upgrade state via SSA")
	}

	return nil
}

func retryFailureFieldsRemain(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return false
	}
	return upgrade.UpgradeFailed(cluster.Status.Upgrade) ||
		upgrade.UpgradeFailureMessage(cluster.Status.Upgrade) != "" ||
		upgrade.UpgradeFailureAt(cluster.Status.Upgrade) != nil ||
		cluster.Status.Upgrade.LastStepDownTime != nil
}

func retryResetOrdinals(cluster *openbaov1alpha1.OpenBaoCluster) []int32 {
	if cluster == nil || cluster.Status.Upgrade == nil || cluster.Status.Upgrade.CurrentPartition <= 0 {
		return nil
	}

	return slices.DeleteFunc(attemptOrdinals(cluster.Status.Upgrade), func(ordinal int32) bool {
		return cluster.Spec.Replicas > 0 && ordinal >= cluster.Spec.Replicas
	})
}

func baoContainerImage(containers []corev1.Container) string {
	for i := range containers {
		if containers[i].Name == constants.ContainerBao {
			return containers[i].Image
		}
	}
	if len(containers) == 0 {
		return ""
	}
	return containers[0].Image
}

func clearUpgradeFailureForRetry(cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return
	}

	now := metav1.Now()
	cluster.Status.Upgrade.Failure = nil
	cluster.Status.Upgrade.LastStepDownTime = nil
	cluster.Status.Upgrade.StartedAt = &now
}
