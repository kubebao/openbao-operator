package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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
		if errors.Is(err, errRetrySnapshotPending) {
			return recon.Result{RequeueAfter: constants.RequeueShort}, true, nil
		}
		return recon.Result{}, false, err
	}

	if decision.action == upgradeRetarget && m.candidate != nil {
		// Retiring the old attempt invalidates the workload assessment.
		return recon.Result{RequeueAfter: constants.RequeueShort}, true, nil
	}
	// Resume validation can record a timeout on the checkpoint.
	observed := cluster.Status.Upgrade.DeepCopy()
	if err := m.ensureUpgradePrerequisites(ctx, logger, cluster); err != nil {
		return recon.Result{}, false, m.handlePreStartUpgradeFailure(ctx, logger, cluster, observed, err)
	}

	snapshotJob, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, false, err
	}
	if !ready {
		logger.Info("Pre-upgrade snapshot in progress, waiting...")
		return recon.Result{RequeueAfter: constants.RequeueShort}, true, nil
	}

	if cluster.Status.Upgrade == nil && m.candidate != nil {
		result, err := m.publishCandidate(ctx, logger, cluster)
		if err != nil || result.RequeueAfter > 0 {
			return result, true, err
		}
	}

	if err := m.startUpgradeExecutionIfNeeded(ctx, logger, cluster, metrics, strategy, snapshotJob); err != nil {
		if errors.Is(err, errPartitionRetry) && m.candidate != nil && cluster.Status.Upgrade == nil && !operatorerrors.IsTransientKubernetesAPI(err) {
			logger.Info("Waiting for the published voter revision", "reason", err.Error())
			return recon.Result{RequeueAfter: constants.RequeueShort}, true, nil
		}
		return recon.Result{}, false, err
	}

	m.recordInProgressMetrics(metrics, cluster)
	result, waiting, err := m.ensureReadReplicaPoolReadyForRollingUpgrade(ctx, logger, cluster)
	if waiting || err != nil {
		// The accepted clock also runs while waiting for the two pools
		// to agree. A lost publication cannot extend it indefinitely.
		observed = cluster.Status.Upgrade.DeepCopy()
		if timeout := failUpgradeIfStartedTimeout(cluster, readerPublicationTimeout(cluster)); timeout != nil {
			m.recordUpgradeFailure(ctx, logger, cluster, observed, metrics, strategy,
				upgrade.ReasonPodNotReady, timeout.Error(), "Failed to persist reader timeout")
			return recon.Result{}, false, errors.Join(timeout, err)
		}
	}
	return result, waiting, err
}

// A Ready Pod can still be a non-voter or a lagging Raft peer. Verify
// membership and catch-up on the serving revision before the reservation.
// A frozen upgrade already has distinct revisions. Activation rechecks
// each retained voter against that publication before lowering the partition.
func (m *Manager) checkCandidate(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	voters := m.candidate.Voters
	if voters == nil || m.candidate.Publish == nil {
		// Leave storage and replica repairs free to finish. A snapshot
		// that is still running retains the current reservation.
		if running, err := m.pendingSnapshot(ctx, cluster); err != nil || running {
			return false, err
		}
		return false, m.releaseIdleUpgradeLock(ctx, logger, cluster)
	}
	if voters.Status.ObservedGeneration < voters.Generation || voters.Status.CurrentRevision == "" || voters.Status.UpdateRevision == "" {
		return false, nil
	}
	if voters.Status.CurrentRevision != voters.Status.UpdateRevision {
		return true, nil
	}
	if m.voterRolloutGuard == nil {
		return false, fmt.Errorf("voter guard is required before publication")
	}
	err := m.voterRolloutGuard.CheckVoterRollout(ctx, logger, cluster, voters, nil, false)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		logger.Info("Waiting for serving voters before upgrade", "reason", err.Error())
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) publishCandidate(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	retry := recon.Result{RequeueAfter: constants.RequeueShort}
	if m.candidate.Publish == nil || m.candidate.Voters == nil {
		return retry, nil
	}
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return recon.Result{}, fmt.Errorf("refresh cluster before publication: %w", err)
	}
	if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) || confirmRollingStart(cluster, live) != nil {
		return retry, nil
	}
	return m.candidate.Publish(ctx, logger, live)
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
	observed *openbaov1alpha1.UpgradeProgress,
	cause error,
) error {
	if observed != nil {
		if err := m.patchUpgradeStatus(ctx, cluster, observed); err != nil {
			return fmt.Errorf("failed to persist rolling upgrade status after validation failure: %w (validation error: %w)", err, cause)
		}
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
	strategy, snapshotJob string,
) error {
	if cluster.Status.Upgrade != nil {
		return m.recordResumedSnapshot(ctx, cluster, snapshotJob)
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return err
	}
	// Wait for the StatefulSet controller to observe the published template.
	if m.candidate != nil && (m.candidate.Voters == nil || sts.UID != m.candidate.Voters.UID || !statefulSetTemplateCurrent(sts, cluster)) {
		return fmt.Errorf("%w: waiting for the published voter revision", errPartitionRetry)
	}
	if replicas != portworkload.RollingVoters(cluster, replicas) {
		return fmt.Errorf("%w: waiting for the requested voter growth", errPartitionRetry)
	}
	inputs := attemptInputs(cluster, replicas)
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
	if err := m.lockUpgrade(ctx, cluster, sts, replicas); err != nil {
		return fmt.Errorf("failed to lock StatefulSet partition: %w", err)
	}
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	// Only expose progress to the outer status writer after the checkpoint
	// succeeds. The request can change while the partition is being locked.
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if err := confirmRollingStart(cluster, obj); err != nil {
			return err
		}
		core.SetUpgradeStarted(&obj.Status, fromVersion, toVersion, replicas)
		bindAttempt(obj, executionID, inputs)
		obj.Status.Upgrade.PreUpgradeSnapshotJobName = snapshotJob
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		return fmt.Errorf("failed to update status after initializing upgrade: %w", err)
	}
	if err := m.confirmRollingCheckpoint(ctx, cluster, executionID, snapshotJob, inputs); err != nil {
		return err
	}

	if metrics != nil {
		metrics.IncrementTotal(strategy)
	}
	logging.LogAuditEvent(logger, logging.EventUpgradeStarted, upgrade.UpgradeStartedAuditFields(cluster, strategy, fromVersion, toVersion))
	m.emitNormalEvent(cluster, upgrade.ReasonUpgradeStarted, upgrade.MessageUpgradeStarted, fromVersion, toVersion)
	logger.Info("Upgrade initialized", "partition", replicas)
	return nil
}

func (m *Manager) confirmRollingCheckpoint(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, executionID, snapshotJob string, inputs openbaov1alpha1.RollingUpgradeInputs) error {
	if cluster.Status.Upgrade == nil {
		return rollingAttemptChanged()
	}
	if cluster.Status.Upgrade.ExecutionID == "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if cluster.Status.Upgrade.ExecutionID != executionID || !ptr.Equal(cluster.Status.Upgrade.Inputs, &inputs) {
		return rollingAttemptChanged()
	}
	return confirmSnapshotCheckpoint(cluster.Status.Upgrade, snapshotJob)
}

func confirmRollingStart(cluster, live *openbaov1alpha1.OpenBaoCluster) error {
	if !currentRollingRequest(cluster, live) || live.Status.Upgrade != nil {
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
	case upgradeIdle, upgradeStart, upgradeResume, upgradeHoldTarget, upgradeWaitForRetry:
		return nil
	}
	return fmt.Errorf("unknown rolling upgrade action %q", decision.action)
}

func (m *Manager) recordInProgressMetrics(metrics *upgrade.Metrics, cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster.Status.Upgrade == nil {
		upgrade.SetRunningProgressMetrics(metrics, cluster.Spec.Replicas, 0, 0)
		return
	}

	upgrade.SetRunningProgressMetrics(
		metrics,
		portworkload.RollingVoters(cluster, 0),
		len(cluster.Status.Upgrade.CompletedPods),
		cluster.Status.Upgrade.CurrentPartition,
	)
}
