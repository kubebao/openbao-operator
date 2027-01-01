package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// A resolved image change can need a snapshot even when the version
// strings match. Accepted attempts always follow their recorded decision.
func (m *Manager) prepareStart(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, decision *upgradeDecision) (bool, error) {
	if cluster.Status.Upgrade != nil {
		return true, nil
	}
	if next := m.candidate; next != nil && next.PublishVoters != nil && next.Voters != nil {
		decision.action = upgradeStart
		return m.reconcileCandidateReadiness(ctx, logger, cluster)
	}
	// An absent assessment cannot start an upgrade. Release rechecks
	// outstanding workers against live state.
	if w := cluster.Status.Workload; w != nil && w.LastError != nil {
		decision.action = upgradeIdle
		return true, nil
	}
	if decision.action == upgradeStart || (m.candidate != nil && m.candidate.Voters != nil) {
		return false, m.releaseIdleUpgradeLock(ctx, logger, cluster)
	}
	return true, nil
}

// A Ready Pod can still be a non-voter or a lagging Raft peer. Verify
// membership and catch-up on the serving revision before the reservation.
func (m *Manager) reconcileCandidateReadiness(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	voters := m.candidate.Voters
	if voters.Status.ObservedGeneration < voters.Generation || portworkload.ServingRevision(voters) == "" || voters.Status.UpdateRevision == "" {
		return false, nil
	}
	if voters.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false, portworkload.ErrVoterRolloutWaiting
	}
	if m.rollout == nil {
		return false, fmt.Errorf("rollout manager is required before publication")
	}
	err := m.rollout.ReconcileVoterPublicationReadiness(ctx, logger, cluster, voters)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		logger.Info("Waiting for serving voters before upgrade", "reason", err.Error())
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) prepareUpgradeExecution(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {

	if err := m.ensureUpgradePrerequisites(ctx, logger, cluster); err != nil {
		if errors.Is(err, errSnapshotPending) {
			return recon.Result{}, err
		}
		return recon.Result{}, m.handlePreStartUpgradeFailure(ctx, logger, cluster, err)
	}

	snapshotJob, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if !ready {
		logger.Info("Pre-upgrade snapshot in progress, waiting...")
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	return recon.Result{RequeueAfter: constants.RequeueShort}, m.authorizeTransition(ctx, logger, cluster, snapshotJob)
}

func (m *Manager) ensureUpgradePrerequisites(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	target := portworkload.RollingInputsFor(cluster)
	if err := upgrade.ValidateImageRefMatchesVersion(target.Version, target.Image); err != nil {
		return err
	}
	if err := m.verifyClusterHealth(ctx, logger, cluster); err != nil {
		return err
	}
	return m.acceptPreparation(ctx, cluster)
}

func (m *Manager) handlePreStartUpgradeFailure(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	cause error,
) error {
	if cluster.Status.Upgrade == nil && cluster.Status.RollingPreparation() == nil {
		if err := m.releaseIdleUpgradeLock(ctx, logger, cluster); err != nil && !errors.Is(err, errSnapshotPending) {
			return errors.Join(cause, fmt.Errorf("failed to release upgrade operation lock after pre-start failure: %w", err))
		}
	}
	return cause
}
