package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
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
) (recon.Result, error) {
	if err := m.applyUpgradeDecision(ctx, logger, cluster, decision); err != nil {
		return recon.Result{}, err
	}

	if decision.action == upgradeRetarget {
		// Retiring the old attempt invalidates the workload assessment.
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	// Resume validation can record a timeout on the checkpoint.
	observed := cluster.Status.Upgrade.DeepCopy()
	if err := m.ensureUpgradePrerequisites(ctx, logger, cluster); err != nil {
		if errors.Is(err, errSnapshotPending) {
			return recon.Result{}, err
		}
		return recon.Result{}, m.handlePreStartUpgradeFailure(ctx, logger, cluster, observed, err)
	}

	snapshotJob, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if !ready {
		logger.Info("Pre-upgrade snapshot in progress, waiting...")
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	if decision.action == upgradeStart {
		result, err := m.publishCandidate(ctx, logger, cluster)
		if err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}

	err = m.startUpgradeExecutionIfNeeded(ctx, logger, cluster, metrics, strategy, snapshotJob)
	if decision.action == upgradeStart && errors.Is(err, errPartitionRetry) && !operatorerrors.IsTransientKubernetesAPI(err) {
		logger.Info("Waiting for the published voter revision", "reason", err.Error())
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if err != nil {
		return recon.Result{}, err
	}

	p := cluster.Status.Upgrade
	upgrade.SetRunningProgressMetrics(metrics, portworkload.RollingVoters(cluster, nil), len(p.CompletedPods), p.CurrentPartition)
	return recon.Result{}, nil
}

// A Ready Pod can still be a non-voter or a lagging Raft peer. Verify
// membership and catch-up on the serving revision before the reservation.
// A frozen upgrade already has distinct revisions. Activation rechecks
// each retained voter against that publication before lowering the partition.
func (m *Manager) checkCandidate(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	voters := m.candidate.Voters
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
	live, err := m.readRollingStart(ctx, cluster)
	if err != nil && !errors.Is(err, errPartitionRetry) {
		return recon.Result{}, err
	}
	if err != nil || !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.candidate.Publish(ctx, logger, live)
}

func (m *Manager) readRollingStart(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error) {
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return nil, fmt.Errorf("confirm rolling upgrade start: %w", err)
	}
	return live, confirmRollingStart(cluster, live)
}

func (m *Manager) ensureUpgradePrerequisites(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := m.validateUpgrade(ctx, logger, cluster); err != nil {
		return err
	}
	if cluster.Status.Upgrade == nil {
		if err := m.acceptPreparation(ctx, cluster); err != nil {
			return err
		}
	}
	if err := upgrade.EnsureUpgradeServiceAccount(ctx, m.client, cluster, constants.FieldOwnerOpenBaoOperator); err != nil {
		return fmt.Errorf("failed to ensure upgrade ServiceAccount: %w", err)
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

	if cluster.Status.Upgrade == nil && cluster.Status.RollingPreparation() == nil {
		if err := m.releaseIdleUpgradeLock(ctx, logger, cluster); err != nil && !errors.Is(err, errSnapshotPending) {
			return errors.Join(cause, fmt.Errorf("failed to release upgrade operation lock after pre-start failure: %w", err))
		}
	}
	return cause
}

// Read the workload before checking the request. A later partition
// write must conflict with the optimistic patch in lockUpgrade.
func (m *Manager) publishedVotersForStart(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, int32, error) {
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return nil, 0, err
	}
	// Wait for the StatefulSet controller to observe the published template.
	if m.candidate != nil && (m.candidate.Voters == nil || sts.UID != m.candidate.Voters.UID || !statefulSetTemplateCurrent(sts, cluster)) {
		return nil, 0, fmt.Errorf("%w: waiting for the published voter revision", errPartitionRetry)
	}
	if replicas != portworkload.RollingVoters(cluster, sts) {
		return nil, 0, fmt.Errorf("%w: waiting for the requested voter growth", errPartitionRetry)
	}
	_, err = m.readRollingStart(ctx, cluster)
	return sts, replicas, err
}

// Check the stored publication when starting an upgrade and when attaching
// a late snapshot. Both require the pool and template in the reservation.
func checkPreparedPublication(p *openbaov1alpha1.RollingPreparation, sts *appsv1.StatefulSet, job string) error {
	if p == nil || sts == nil || p.Attempt == "" || job != p.SnapshotJob {
		return rollingAttemptChanged()
	}
	if job != "" && (!p.SnapshotComplete || p.SnapshotUID == "" || p.SnapshotStopping) {
		return rollingAttemptChanged()
	}
	target, err := portworkload.RollingTarget(sts)
	if err != nil {
		return err
	}
	if string(sts.UID) != p.PoolUID || target != p.TargetHash {
		return fmt.Errorf("%w: published voter pool differs from the accepted target", errPartitionRetry)
	}
	return nil
}

// A deferred update can leave an earlier template behind the same full
// partition. Bind the execution only after checking what Kubernetes stored.
func (m *Manager) startingExecutionID(c *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, snapshotJob string) (string, error) {
	var id string
	if p := c.Status.RollingPreparation(); p != nil {
		if err := checkPreparedPublication(p, sts, snapshotJob); err != nil {
			return "", err
		}
		id = p.Attempt
	} else {
		id = string(uuid.NewUUID())
	}
	if *sts.Spec.Replicas > 1 {
		id = m.newRollingPublicationID(sts, c, id)
		if id == "" {
			return "", operatorerrors.WrapTransientClusterState(fmt.Errorf("%w: waiting for the published voter upgrade template", errPartitionRetry))
		}
	}
	return id, nil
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
	sts, replicas, err := m.publishedVotersForStart(ctx, cluster)
	if err != nil {
		return err
	}
	inputs := attemptInputs(cluster, replicas)
	executionID, err := m.startingExecutionID(cluster, sts, snapshotJob)
	if err != nil {
		return err
	}
	fromVersion, toVersion := cluster.Status.CurrentVersion, cluster.Spec.Version
	logger.Info("Initializing upgrade", "from", fromVersion, "to", toVersion, "replicas", replicas)
	if err := m.lockUpgrade(ctx, cluster, sts, replicas); err != nil {
		return fmt.Errorf("failed to lock StatefulSet partition: %w", err)
	}
	// Only expose progress to the outer status writer after the checkpoint
	// succeeds. The request can change while the partition is being locked.
	next := core.NewUpgradeProgress(fromVersion, toVersion, replicas)
	next.ExecutionID, next.Inputs = executionID, &inputs
	next.PreUpgradeSnapshotJobName = snapshotJob
	if err := m.commitExecution(ctx, cluster, next); err != nil {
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

// Transfer the snapshot receipt and retire its reservation in one write.
func (m *Manager) commitExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, next *openbaov1alpha1.UpgradeProgress) error {
	if err := m.commitProgress(ctx, cluster, func(live *openbaov1alpha1.OpenBaoCluster) error {
		if err := confirmRollingStart(cluster, live); err != nil {
			return err
		}
		if portworkload.RollingInputsFor(live).Version != next.TargetVersion {
			return rollingAttemptChanged()
		}
		live.Status.SetRollingPreparation(nil)
		live.Status.Upgrade = next.DeepCopy()
		return nil
	}); err != nil {
		return fmt.Errorf("commit rolling upgrade execution: %w", err)
	}

	current := cluster.Status.Upgrade
	if current == nil || current.TargetVersion != next.TargetVersion {
		return rollingAttemptChanged()
	}
	if current.ExecutionID == "" && next.ExecutionID != "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if current.ExecutionID != next.ExecutionID || !ptr.Equal(current.Inputs, next.Inputs) {
		return rollingAttemptChanged()
	}
	return confirmSnapshotCheckpoint(&cluster.Status, next.PreUpgradeSnapshotJobName)
}

func confirmRollingStart(cluster, live *openbaov1alpha1.OpenBaoCluster) error {
	sameAttempt := equality.Semantic.DeepEqual(cluster.Status.Upgrade, live.Status.Upgrade)
	if !portworkload.CurrentRollingRequest(cluster, live) || !sameAttempt || !ptr.Equal(cluster.Status.RollingPreparation(), live.Status.RollingPreparation()) {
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
