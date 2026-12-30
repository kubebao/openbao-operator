package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// handlePhaseSyncing waits for Green nodes to catch up with Blue nodes.
func (m *Manager) handlePhaseSyncing(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	if cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, fmt.Errorf("blue/green status is nil")
	}

	var binding string
	if commit := cluster.Status.BlueGreen.Commitment; commit != nil {
		var err error
		binding, err = m.observeCandidate(ctx, cluster)
		if err != nil || binding == "" {
			return requeueAfterOutcome(constants.RequeueShort), err
		}
		if binding != commit.SyncBinding {
			return beginSync(cluster.Status.BlueGreen, binding)
		}
	}
	if outcome, waiting, err := m.ensureMinimumSyncDuration(logger, cluster); waiting || err != nil {
		return outcome, err
	}

	step, err := m.runExecutorJobStep(ctx, logger, cluster, ActionWaitGreenSynced, "job failure threshold exceeded")
	if err != nil || !step.Completed {
		return step.Outcome, err
	}

	// A Pod can be replaced while we observe the successful sync Job.
	if cluster.Status.BlueGreen.Commitment != nil {
		if step.JobUID == "" {
			return phaseOutcome{}, fmt.Errorf("missing UID for the successful Green synchronization Job")
		}
		if err := m.checkSyncCandidate(ctx, cluster); err != nil {
			return phaseOutcome{}, err
		}
	}
	if outcome, waiting, err := m.ensurePrePromotionHookComplete(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}

	return m.decideSyncPromotion(logger, cluster, binding, step.JobUID)
}

// handlePhasePromoting promotes Green nodes to voters.
func (m *Manager) handlePhasePromoting(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	step, err := m.runExecutorJobStep(ctx, logger, cluster, ActionPromoteGreenVoters, "promotion job failure threshold exceeded")
	if err != nil || !step.Completed {
		return step.Outcome, err
	}

	return advance(openbaov1alpha1.PhaseDemotingBlue), nil
}

// handlePhaseDemotingBlue demotes Blue nodes to non-voters and verifies Green becomes leader.
// After demotion, Blue nodes are no longer voters, so Green nodes (the only voters) will win any election.
func (m *Manager) handlePhaseDemotingBlue(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	if cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, fmt.Errorf("blue/green status is nil")
	}

	greenSnapshots, err := m.ensureGreenReadyForBlueDemotion(ctx, logger, cluster)
	if err != nil {
		return phaseOutcome{}, err
	}
	if greenSnapshots == nil {
		return requeueAfterOutcome(constants.RequeueShort), nil
	}

	step, err := m.runExecutorJobStep(ctx, logger, cluster, ActionDemoteBlueNonVotersStepDown, "demotion job failure threshold exceeded")
	if err != nil || !step.Completed {
		return step.Outcome, err
	}

	if outcome, waiting, err := m.waitForGreenLeaderAfterBlueDemotion(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}

	// Commit routing and cleanup together. From here onward the operator
	// must finish forward, even if the request changes or it restarts.
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: cluster.Status.BlueGreen.GreenRevision})
	return advance(openbaov1alpha1.PhaseCleanup), nil
}

// handlePhaseCleanup ejects Blue nodes from Raft and deletes the Blue StatefulSet.
// This is the point of no return; after this, rollback is not possible.
func (m *Manager) handlePhaseCleanup(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	if cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, fmt.Errorf("blue/green status is nil")
	}

	if outcome, waiting, err := m.ensureGreenReadyForBlueCleanup(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}

	if outcome, waiting, err := m.ensureBluePeersRemoved(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}
	if outcome, waiting, err := m.ensureBlueStatefulSetDeleted(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}
	if outcome, waiting, err := m.ensureBluePodsTerminated(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}

	return m.completeBlueGreenUpgrade(ctx, logger, cluster)
}

// Save the successful removal before deleting Blue. Once the executor Job
// expires and Blue is gone, the removal can no longer be started safely.
func (m *Manager) ensureBluePeersRemoved(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, bool, error) {
	commit := cluster.Status.BlueGreen.Commitment
	if commit != nil && commit.BluePeersRemoved {
		return phaseOutcome{}, false, nil
	}
	step, err := m.runExecutorJobStep(ctx, logger, cluster, ActionRemoveBluePeers, "cleanup peer removal job failure threshold exceeded")
	if err != nil || !step.Completed {
		return step.Outcome, true, err
	}
	if commit == nil {
		return phaseOutcome{}, false, nil
	}
	commit.BluePeersRemoved = true
	return requeueAfterOutcome(constants.RequeueShort), true, nil
}
