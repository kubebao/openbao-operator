package rolling

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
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
	// A retry can span multiple reconciles. Recheck the snapshot request
	// even after reset preparation has switched the voters to OnDelete.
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
	if err := m.resetRolloutPodsForRetry(ctx, logger, cluster); err != nil {
		return err
	}

	if err := m.patchRetryStatus(ctx, cluster, retryRequest); err != nil {
		return fmt.Errorf("failed to clear failed upgrade state for retry: %w", err)
	}
	logger.Info("Cleared failed rolling upgrade state and resumed upgrade")
	m.emitNormalEvent(cluster, upgrade.ReasonRollingRetryAccepted, "Rolling upgrade retry accepted for target version %s", cluster.Status.Upgrade.TargetVersion)
	return nil
}

func acceptRetry(cluster, obj *openbaov1alpha1.OpenBaoCluster, retryRequest, executionID string) error {
	expected := cluster.Status.Upgrade
	current := obj.Status.Upgrade
	if current == nil || current.CompletedAt != nil || current.TargetVersion != expected.TargetVersion ||
		obj.Spec.Version != expected.TargetVersion || obj.Generation != cluster.Generation ||
		upgrade.Requests(obj).Retry != retryRequest {
		return rollingAttemptChanged()
	}
	if retryAcknowledged(obj, retryRequest) {
		return nil
	}
	if !upgrade.UpgradeFailed(expected) || !equality.Semantic.DeepEqual(current, expected) {
		return rollingAttemptChanged()
	}
	if err := (upgrade.RequestAcknowledgements{Retry: retryRequest}).ApplyTo(cluster.Status.UpgradeRequests, &obj.Status); err != nil {
		return rollingAttemptChanged()
	}
	clearUpgradeFailureForRetry(obj)
	bindAttempt(obj, executionID)
	return nil
}

func (m *Manager) patchRetryStatus(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, retryRequest string) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	expected := cluster.Status.Upgrade
	if expected == nil || retryRequest == "" {
		return rollingAttemptChanged()
	}
	executionID, err := m.retryExecutionID(ctx, cluster)
	if err != nil {
		return err
	}

	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		return acceptRetry(cluster, obj, retryRequest, executionID)
	}, adminops.PatchRollingCheckpoint); err != nil {
		return fmt.Errorf("failed to patch retry status: %w", err)
	}
	progress := cluster.Status.Upgrade
	if progress == nil || progress.CompletedAt != nil || progress.TargetVersion != expected.TargetVersion ||
		!retryAcknowledged(cluster, retryRequest) {
		return rollingAttemptChanged()
	}
	if progress.ExecutionID == "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if !inputsPersisted(cluster) || progress.Failure != nil || progress.LastStepDownTime != nil {
		return rollingAttemptChanged()
	}

	return nil
}

// A repaired StatefulSet can have a new revision. Bind the retry to
// that publication before consuming the request. Older attempts and
// single voters retain their generation-based checks.
func (m *Manager) retryExecutionID(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	id := string(uuid.NewUUID())
	if !upgrade.RollingPublicationBound(cluster.Status.Upgrade) {
		return id, nil
	}
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return "", err
	}
	id = m.newRollingPublicationID(sts, cluster, id)
	if id == "" {
		return "", fmt.Errorf("%w: waiting for the repaired voter publication", errPartitionRetry)
	}
	return id, nil
}

func retryAcknowledged(cluster *openbaov1alpha1.OpenBaoCluster, request string) bool {
	return cluster.Status.UpgradeRequests != nil && cluster.Status.UpgradeRequests.LastHandledRetry == request
}

func retryResetOrdinals(cluster *openbaov1alpha1.OpenBaoCluster) []int32 {
	if cluster == nil || cluster.Status.Upgrade == nil || cluster.Status.Upgrade.CurrentPartition <= 0 {
		return nil
	}

	return slices.DeleteFunc(attemptOrdinals(cluster.Status.Upgrade), func(ordinal int32) bool {
		return cluster.Spec.Replicas > 0 && ordinal >= cluster.Spec.Replicas
	})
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
