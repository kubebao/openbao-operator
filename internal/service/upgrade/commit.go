package upgrade

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// CommitTransition records a strategy or promotion decision and its request
// receipt together. Checkpoints written by the workflow itself always come
// from the live read, including when a conflict requires a retry.
func CommitTransition(ctx context.Context, mutate adminops.StatusMutator, original, cluster *openbaov1alpha1.OpenBaoCluster, outcome ReconcileResult) error {
	if original == nil || cluster == nil || cluster.UID != original.UID {
		return fmt.Errorf("cluster UID changed during upgrade reconciliation")
	}
	report := nextUpgradeReport(&original.Status, &cluster.Status, outcome.BlueGreen)
	// Observe this decision, even if a later read sees another phase or
	// fails after the API server accepted the write. Never count an
	// unconfirmed write. The caller still needs the error to requeue.
	decided := cluster.Status
	if report != nil {
		decided.Operations = report
	}
	err := writeTransition(ctx, mutate, original, cluster, outcome, report)
	if outcome.BlueGreen != nil && portworkload.EffectiveStrategy(original) == openbaov1alpha1.UpdateStrategyBlueGreen &&
		(err == nil || errors.Is(err, adminops.ErrStatusReadBack)) {
		NewMetrics(original.Namespace, original.Name).observeBlueGreen(&original.Status, &decided, outcome.BlueGreen.Outcome)
	}
	return err
}

func writeTransition(ctx context.Context, mutate adminops.StatusMutator, original, cluster *openbaov1alpha1.OpenBaoCluster,
	outcome ReconcileResult, report *openbaov1alpha1.ClusterOperationsStatus,
) error {
	transitionChanged := !SameStrategyState(&original.Status, &cluster.Status)
	reportChanged := report != nil
	if !transitionChanged && !reportChanged && outcome.Acknowledgements.IsEmpty() {
		return nil
	}
	if mutate == nil {
		return fmt.Errorf("upgrade transition requires a status writer")
	}
	return mutate(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		pending := outcome.Acknowledgements
		if err := checkPromotion(original, cluster, obj, pending); err != nil {
			return err
		}
		if reportChanged {
			if !sameObservation(obj, original, transitionChanged, outcome.BlueGreen.AwaitingPromotion) {
				return fmt.Errorf("upgrade observation changed during reconciliation")
			}
			obj.Status.Operations = report
		}
		// Acknowledging a recovery hold can advance the rollback attempt.
		// Check and persist both parts of the transition together on every retry.
		if transitionChanged {
			if err := applyStrategy(original, cluster, obj, &pending); err != nil {
				return err
			}
			if outcome.BlueGreen != nil && outcome.BlueGreen.Outcome == openbaov1alpha1.UpgradeRolledBack {
				recordRollback(&original.Status, obj, &pending)
			}
		}

		return pending.ApplyTo(original.Status.UpgradeRequests, &obj.Status)
	}, adminops.ForceOwnershipOnConflict)
}

// A promotion hold depends on the sync duration and verification settings
// in the generation that the workflow observed, even on an executor retry.
func sameObservation(live, original *openbaov1alpha1.OpenBaoCluster, transitionChanged, awaitingPromotion bool) bool {
	if awaitingPromotion {
		if live.Generation != original.Generation {
			return false
		}
		// A status conflict can outlive the reservation even when no new
		// operation checkpoint accompanies this observation.
		if !transitionChanged && currentOffer(original.Status.BlueGreen) != nil &&
			checkGreenAuthority(original, original, live) != nil {
			return false
		}
	}
	return reflect.DeepEqual(live.Status.Operations, original.Status.Operations) &&
		live.Status.CurrentVersion == original.Status.CurrentVersion &&
		(transitionChanged || (live.Generation == original.Generation && SameStrategyState(&live.Status, &original.Status)))
}

// Only report the active workflow. A read-back from a rolling checkpoint
// may have populated Operations before this commit.
func nextUpgradeReport(before, current *openbaov1alpha1.OpenBaoClusterStatus, observed *BlueGreenObservation) *openbaov1alpha1.ClusterOperationsStatus {
	if observed == nil {
		return nil
	}
	next := *current
	// A validation hook can already have committed its receipt and cleared
	// the prompt. Compare against that read-back to avoid publishing it twice.
	next.Operations = current.Operations.DeepCopy()
	reportBlueGreen(before, &next, *observed)
	if reflect.DeepEqual(next.Operations, current.Operations) {
		return nil
	}
	return next.Operations
}

func applyStrategy(original, cluster, obj *openbaov1alpha1.OpenBaoCluster, pending *RequestAcknowledgements) error {
	if err := checkStrategyAdmission(original, cluster, obj); err != nil {
		return err
	}
	enteringHold := enteringRollbackHold(&original.Status, &cluster.Status)
	// A pass that saw the Job running may have saved the same recovered
	// inputs. Record the failure only if the previous hold is unchanged.
	recovered := enteringHold && sameBlueGreenProgress(&obj.Status, &cluster.Status) &&
		reflect.DeepEqual(obj.Status.BreakGlass, original.Status.BreakGlass)
	if !recovered && !SameStrategyState(&obj.Status, &original.Status) && !SameStrategyState(&obj.Status, &cluster.Status) {
		return fmt.Errorf("upgrade strategy, recovery hold or BlueGreen status changed during reconciliation")
	}
	if err := releaseRollback(original, cluster, obj); err != nil {
		return err
	}
	if enteringHold {
		*pending = pending.forRollbackHold(original.Status.UpgradeRequests, obj.Status.UpgradeRequests)
	}
	obj.Status.AcceptedUpgradeStrategy = cluster.Status.AcceptedUpgradeStrategy
	obj.Status.SetServingVoters(cluster.Status.ServingVoters().DeepCopy())
	obj.Status.BlueGreen = cluster.Status.BlueGreen
	obj.Status.BreakGlass = cluster.Status.BreakGlass
	return publishPromotion(original, obj)
}

// An in-flight upgrade can finish after a spec edit. A new strategy
// decision requires the same idle installation that passed validation.
func checkStrategyAdmission(before, decided, live *openbaov1alpha1.OpenBaoCluster) error {
	if before.Status.AcceptedUpgradeStrategy == decided.Status.AcceptedUpgradeStrategy {
		return checkGreenAdmission(before, decided, live)
	}
	if live.Generation != before.Generation || !live.DeletionTimestamp.IsZero() ||
		live.Status.CurrentVersion != before.Status.CurrentVersion ||
		!before.Status.OperationLock.SameReservation(live.Status.OperationLock) ||
		!reflect.DeepEqual(before.Status.Upgrade, live.Status.Upgrade) ||
		!reflect.DeepEqual(before.Status.RollingPreparation(), live.Status.RollingPreparation()) ||
		!reflect.DeepEqual(before.Status.Installation(), live.Status.Installation()) {
		return fmt.Errorf("installation changed while selecting an upgrade strategy")
	}
	return nil
}

func publishPromotion(original, live *openbaov1alpha1.OpenBaoCluster) error {
	if bg := live.Status.BlueGreen; bg == nil || bg.GreenVersion == "" {
		return nil
	}
	target := BlueGreenCompletionVersion(live)
	if target == "" {
		return nil
	}
	if live.Status.CurrentVersion != original.Status.CurrentVersion && live.Status.CurrentVersion != target {
		return fmt.Errorf("upgrade baseline changed during promotion")
	}
	live.Status.CurrentVersion = target
	return nil
}

func enteringRollbackHold(before, after *openbaov1alpha1.OpenBaoClusterStatus) bool {
	if before.BreakGlass != nil && before.BreakGlass.Active {
		return false
	}
	hold, bg := after.BreakGlass, before.BlueGreen
	return hold != nil && hold.Active && bg != nil &&
		(bg.Phase == openbaov1alpha1.PhaseRollingBack || bg.Phase == openbaov1alpha1.PhaseRollbackCleanup)
}

// SameStrategyState compares the accepted strategy, promotion and recovery hold.
func SameStrategyState(a, b *openbaov1alpha1.OpenBaoClusterStatus) bool {
	return sameBlueGreenProgress(a, b) && reflect.DeepEqual(a.BreakGlass, b.BreakGlass)
}

func sameBlueGreenProgress(a, b *openbaov1alpha1.OpenBaoClusterStatus) bool {
	return a.AcceptedUpgradeStrategy == b.AcceptedUpgradeStrategy &&
		heldRevision(a) == heldRevision(b) &&
		reflect.DeepEqual(a.ServingVoters(), b.ServingVoters()) &&
		reflect.DeepEqual(a.BlueGreen, b.BlueGreen)
}
