package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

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

// A Ready Pod can still be a non-voter or a lagging Raft peer. Verify
// membership and catch-up on the serving revision before the reservation.
func (m *Manager) checkCandidate(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	voters := m.candidate.Voters
	if voters.Status.ObservedGeneration < voters.Generation || portworkload.ServingRevision(voters) == "" || voters.Status.UpdateRevision == "" {
		return false, nil
	}
	if voters.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false, portworkload.ErrVoterRolloutWaiting
	}
	if m.voterRolloutGuard == nil {
		return false, fmt.Errorf("voter guard is required before publication")
	}
	err := m.voterRolloutGuard.CheckVoterPublication(ctx, logger, cluster, voters)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		logger.Info("Waiting for serving voters before upgrade", "reason", err.Error())
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) readRollingStart(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error) {
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return nil, fmt.Errorf("confirm rolling upgrade start: %w", err)
	}
	return live, confirmRollingStart(cluster, live)
}

func (m *Manager) ensureUpgradePrerequisites(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	target := portworkload.RollingInputsFor(cluster)
	if err := upgrade.ValidateImageRefMatchesVersion(target.Version, target.Image); err != nil {
		return err
	}
	if err := m.verifyClusterHealth(ctx, logger, cluster); err != nil {
		return err
	}
	if cluster.Status.Upgrade == nil {
		if err := m.acceptPreparation(ctx, cluster); err != nil {
			return err
		}
	}
	return nil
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
		return operatorerrors.WrapTransientClusterState(fmt.Errorf("%w: rolling upgrade request changed before start", errRolloutRetry))
	}
	return nil
}
