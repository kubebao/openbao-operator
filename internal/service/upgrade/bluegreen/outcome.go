package bluegreen

import (
	"fmt"
	"time"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

type phaseOutcomeKind string

const (
	phaseOutcomeAdvance      phaseOutcomeKind = "advance"
	phaseOutcomeRequeueAfter phaseOutcomeKind = "requeueAfter"
	phaseOutcomeHold         phaseOutcomeKind = "hold"
	phaseOutcomeRollback     phaseOutcomeKind = "rollback"
	phaseOutcomeDone         phaseOutcomeKind = "done"
)

type phaseOutcome struct {
	kind             phaseOutcomeKind
	nextPhase        openbaov1alpha1.BlueGreenPhase
	after            time.Duration
	reason           string
	acknowledgements upgrade.RequestAcknowledgements
	observation      upgrade.BlueGreenObservation
}

func advance(to openbaov1alpha1.BlueGreenPhase) phaseOutcome {
	return phaseOutcome{kind: phaseOutcomeAdvance, nextPhase: to}
}

func requeueAfterOutcome(after time.Duration) phaseOutcome {
	return phaseOutcome{kind: phaseOutcomeRequeueAfter, after: after}
}

func hold() phaseOutcome {
	return phaseOutcome{kind: phaseOutcomeHold}
}

func rollback(reason string) phaseOutcome {
	return phaseOutcome{kind: phaseOutcomeRollback, reason: reason}
}

func done() phaseOutcome {
	return phaseOutcome{kind: phaseOutcomeDone}
}

// Validate the selected action before changing the checkpoint.
func (m *Manager) applyOutcome(
	logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, outcome phaseOutcome,
) (recon.Result, error) {
	switch outcome.kind {
	case phaseOutcomeAdvance:
		if outcome.nextPhase == "" {
			return recon.Result{}, fmt.Errorf("advance outcome requires nextPhase")
		}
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
		if outcome.after <= 0 {
			return recon.Result{}, fmt.Errorf("requeueAfter outcome requires after > 0")
		}
		return recon.Result{RequeueAfter: outcome.after}, nil
	case phaseOutcomeRollback:
		if outcome.reason == "" {
			return recon.Result{}, fmt.Errorf("rollback outcome requires reason")
		}
		return m.recoverUpgrade(logger, cluster, outcome.reason)
	case phaseOutcomeHold, phaseOutcomeDone:
		return recon.Result{}, nil
	default:
		return recon.Result{}, fmt.Errorf("unknown outcome kind: %q", outcome.kind)
	}
}
