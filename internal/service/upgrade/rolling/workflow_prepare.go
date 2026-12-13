package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) prepareUpgradeExecution(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	strategy string,
	decision upgradeDecision,
) (recon.Result, bool, error) {
	if err := m.applyUpgradeDecision(ctx, logger, cluster, decision); err != nil {
		return recon.Result{}, false, err
	}

	if err := m.ensureUpgradePrerequisites(ctx, logger, cluster); err != nil {
		return recon.Result{}, false, m.handlePreStartUpgradeFailure(ctx, logger, cluster, err)
	}

	if result, waiting, err := m.ensurePreUpgradeSnapshotComplete(ctx, logger, cluster); waiting || err != nil {
		return result, waiting, err
	}

	if err := m.startUpgradeExecutionIfNeeded(ctx, logger, cluster, metrics, strategy); err != nil {
		return recon.Result{}, false, err
	}

	if result, waiting, err := m.ensureReadReplicaPoolReadyForRollingUpgrade(ctx, logger, cluster); waiting || err != nil {
		if waiting && err == nil {
			m.recordInProgressMetrics(metrics, cluster)
		}
		return result, waiting, err
	}

	m.recordInProgressMetrics(metrics, cluster)
	return recon.Result{}, false, nil
}

func (m *Manager) ensureUpgradePrerequisites(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := upgrade.EnsureUpgradeServiceAccount(ctx, m.client, cluster, constants.FieldOwnerOpenBaoOperator); err != nil {
		return fmt.Errorf("failed to ensure upgrade ServiceAccount: %w", err)
	}
	if err := m.validateUpgrade(ctx, logger, cluster); err != nil {
		return err
	}
	return nil
}

func (m *Manager) handlePreStartUpgradeFailure(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	cause error,
) error {
	if persistErr := m.persistValidationFailure(ctx, cluster, cause); persistErr != nil {
		return persistErr
	}

	return core.ReleaseUpgradeLockOnErrorIfHeldWithReader(
		ctx,
		m.reader,
		m.client,
		logger,
		cluster,
		cluster.Status.Upgrade == nil,
		cause,
		"failed to release upgrade operation lock after pre-start failure",
	)
}

func (m *Manager) startUpgradeExecutionIfNeeded(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	strategy string,
) error {
	if cluster.Status.Upgrade != nil {
		return nil
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return err
	}
	// A stale start must not raise the partition of an active upgrade. Read
	// the cluster after the workload so a later partition write conflicts
	// with the optimistic patch below.
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return fmt.Errorf("%w: confirm rolling upgrade start: %w", errPartitionRetry, err)
	}
	if err := confirmRollingStart(cluster, live); err != nil {
		return err
	}
	executionID := string(uuid.NewUUID())
	if replicas > 1 {
		executionID = m.newRollingPublicationID(sts, cluster, executionID)
		if executionID == "" {
			return operatorerrors.WrapTransientClusterState(fmt.Errorf("%w: waiting for the published voter upgrade template", errPartitionRetry))
		}
	}
	fromVersion, toVersion := cluster.Status.CurrentVersion, cluster.Spec.Version
	logger.Info("Initializing upgrade", "from", fromVersion, "to", toVersion, "replicas", replicas)
	if err := m.updateStatefulSetPartition(ctx, cluster, sts, replicas); err != nil {
		return fmt.Errorf("failed to lock StatefulSet partition: %w", err)
	}
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	// Only expose progress to the outer status writer after the checkpoint
	// succeeds. The request can change while the partition is being locked.
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if err := confirmRollingStart(cluster, obj); err != nil {
			return err
		}
		core.SetUpgradeStarted(&obj.Status, fromVersion, toVersion, replicas)
		obj.Status.Upgrade.ExecutionID = executionID
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		return fmt.Errorf("failed to update status after initializing upgrade: %w", err)
	}
	if cluster.Status.Upgrade == nil {
		return rollingAttemptChanged()
	}
	if cluster.Status.Upgrade.ExecutionID == "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if cluster.Status.Upgrade.ExecutionID != executionID {
		return rollingAttemptChanged()
	}

	if metrics != nil {
		metrics.IncrementTotal(strategy)
	}
	logging.LogAuditEvent(logger, logging.EventUpgradeStarted, upgrade.UpgradeStartedAuditFields(cluster, strategy, fromVersion, toVersion))
	m.emitNormalEvent(cluster, upgrade.ReasonUpgradeStarted, upgrade.MessageUpgradeStarted, fromVersion, toVersion)
	logger.Info("Upgrade initialized", "partition", replicas)
	return nil
}

func confirmRollingStart(cluster, live *openbaov1alpha1.OpenBaoCluster) error {
	if live.UID != cluster.UID || live.Generation != cluster.Generation || live.Status.Upgrade != nil ||
		live.DeletionTimestamp != nil || live.Status.CurrentVersion != cluster.Status.CurrentVersion {
		return operatorerrors.WrapTransientClusterState(fmt.Errorf("%w: rolling upgrade request changed before start", errPartitionRetry))
	}
	return nil
}

func (m *Manager) applyUpgradeDecision(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, decision upgradeDecision) error {
	switch decision.action {
	case upgradeRetarget:
		logger.Info("Spec.Version changed during upgrade; clearing upgrade state and starting fresh",
			"previousTarget", cluster.Status.Upgrade.TargetVersion,
			"newTarget", cluster.Spec.Version)
		if err := m.retireStepDownJobs(ctx, logger, cluster, upgradeRetarget); err != nil {
			return err
		}
		return m.clearRetiredUpgrade(ctx, cluster, decision.retryRequest)
	case upgradeRetry:
		return m.prepareFailedUpgradeRetry(ctx, logger, cluster, decision.retryRequest)
	}
	return nil
}

func (m *Manager) persistValidationFailure(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, validationErr error) error {
	if cluster.Status.Upgrade == nil {
		return nil
	}
	if err := m.patchUpgradeStatus(ctx, cluster); err != nil {
		return fmt.Errorf("failed to persist rolling upgrade status after validation failure: %w (validation error: %w)", err, validationErr)
	}
	return nil
}

func (m *Manager) ensurePreUpgradeSnapshotComplete(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, bool, error) {
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot {
		return recon.Result{}, false, nil
	}

	snapshotComplete, err := m.handlePreUpgradeSnapshot(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, false, err
	}
	if snapshotComplete {
		return recon.Result{}, false, nil
	}

	logger.Info("Pre-upgrade snapshot in progress, waiting...")
	return recon.Result{RequeueAfter: constants.RequeueShort}, true, nil
}

func (m *Manager) recordInProgressMetrics(metrics *upgrade.Metrics, cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster.Status.Upgrade == nil {
		upgrade.SetRunningProgressMetrics(metrics, cluster.Spec.Replicas, 0, 0)
		return
	}

	upgrade.SetRunningProgressMetrics(
		metrics,
		cluster.Spec.Replicas,
		len(cluster.Status.Upgrade.CompletedPods),
		cluster.Status.Upgrade.CurrentPartition,
	)
}
