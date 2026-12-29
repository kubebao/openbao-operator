package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// calculateRevision computes a deterministic revision hash from relevant spec fields.
func (m *Manager) calculateRevision(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return portworkload.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
}

// reconcilePhase runs only the phase from the last persisted checkpoint.
// A transition must be observed again before the next phase can act.
func (m *Manager) reconcilePhase(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	switch phase := cluster.Status.BlueGreen.Phase; phase {
	case openbaov1alpha1.PhaseIdle:
		return m.handlePhaseIdle(ctx, logger, cluster)
	case openbaov1alpha1.PhaseDeployingGreen:
		return m.handlePhaseDeployingGreen(ctx, logger, cluster)
	case openbaov1alpha1.PhaseJoiningMesh:
		return m.handlePhaseJoiningMesh(ctx, logger, cluster)
	case openbaov1alpha1.PhaseSyncing:
		return m.handlePhaseSyncing(ctx, logger, cluster)
	case openbaov1alpha1.PhasePromoting:
		return m.handlePhasePromoting(ctx, logger, cluster)
	case openbaov1alpha1.PhaseDemotingBlue:
		return m.handlePhaseDemotingBlue(ctx, logger, cluster)
	case openbaov1alpha1.PhaseCleanup:
		return m.handlePhaseCleanup(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRestoringReadReplicas:
		return m.handlePhaseRestoringReadReplicas(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRollingBack:
		return m.handlePhaseRollingBack(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRollbackCleanup:
		return m.handlePhaseRollbackCleanup(ctx, logger, cluster)
	default:
		return phaseOutcome{}, fmt.Errorf("unknown blue/green phase: %s", phase)
	}
}

func (m *Manager) executeStateMachine(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements *upgrade.RequestAcknowledgements) (recon.Result, error) {
	logger = logger.WithValues("phase", cluster.Status.BlueGreen.Phase)
	outcome, err := m.reconcilePhase(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	result, err := m.applyOutcome(ctx, logger, cluster, outcome)
	if err == nil {
		acknowledgements.Merge(outcome.acknowledgements)
	}
	return result, err
}

func (m *Manager) applyOutcome(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, outcome phaseOutcome) (recon.Result, error) {
	if err := outcome.validate(); err != nil {
		return recon.Result{}, err
	}

	switch outcome.kind {
	case phaseOutcomeAdvance:
		previousPhase := cluster.Status.BlueGreen.Phase
		core.AdvanceBlueGreenPhase(cluster.Status.BlueGreen, outcome.nextPhase)
		opslifecycle.LogPhaseTransition(logger, logging.EventBlueGreenPhaseTransition, string(previousPhase), string(outcome.nextPhase), map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
		})
		if outcome.nextPhase == openbaov1alpha1.PhaseIdle {
			return recon.Result{}, nil
		}
		return requeueShort(), nil
	case phaseOutcomeRequeueAfter:
		return requeueAfter(outcome.after), nil
	case phaseOutcomeHold:
		return recon.Result{}, nil
	case phaseOutcomeRollback:
		return m.triggerRollbackOrAbort(ctx, logger, cluster, outcome.reason)
	case phaseOutcomeAbort:
		if err := m.abortUpgrade(ctx, logger, cluster); err != nil {
			return recon.Result{}, err
		}
		return recon.Result{}, nil
	case phaseOutcomeDone:
		return recon.Result{}, nil
	default:
		return recon.Result{}, fmt.Errorf("unknown outcome kind: %q", outcome.kind)
	}
}
