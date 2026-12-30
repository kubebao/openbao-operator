package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

type scaleDownPoolDecision struct {
	name, revision string
	replicas       int32
	skip           bool
}

// Compare the intended pools across live reads. Readiness can change independently.
type scaleDownDecision struct {
	voter, reader                                         scaleDownPoolDecision
	strategy                                              openbaov1alpha1.UpdateStrategyType
	readDrain, blueGreen, rolling                         bool
	phase                                                 openbaov1alpha1.BlueGreenPhase
	operationID, controllerRevision                       string
	greenRevision                                         string
	greenReplicas                                         int32
	restoreOrigin                                         string
	currentVersion, fromVersion, targetVersion, startedAt string
	executionID                                           string
	partition                                             int32
	inputs                                                openbaov1alpha1.RollingUpgradeInputs
	hasInputs, failed, completed                          bool
}

func (r *infraReconciler) scaleDownDecision(cluster *openbaov1alpha1.OpenBaoCluster) scaleDownDecision {
	voter := r.computeStatefulSetSpec(logr.Discard(), cluster, "", "")
	reader := r.computeReadReplicaStatefulSetSpec(cluster, "", "")
	decision := scaleDownDecision{
		voter:          scaleDownPoolDecision{voter.Name, voter.Revision, voter.Replicas, voter.SkipReconciliation},
		strategy:       portworkload.EffectiveStrategy(cluster),
		readDrain:      applyOperationalReadReplicaStageDown(cluster, &reader),
		restoreOrigin:  cluster.Annotations[constants.AnnotationRestoreOrigin],
		currentVersion: cluster.Status.CurrentVersion,
	}
	decision.reader = scaleDownPoolDecision{reader.Name, reader.Revision, reader.Replicas, reader.SkipReconciliation}
	if bg := cluster.Status.BlueGreen; bg != nil {
		decision.blueGreen, decision.phase, decision.operationID = true, bg.Phase, bg.OperationID
		decision.controllerRevision = bg.BlueControllerRevision
		decision.greenRevision, decision.greenReplicas = bg.GreenRevision, bg.GreenReplicas
	}
	if rolling := cluster.Status.Upgrade; rolling != nil {
		decision.rolling, decision.fromVersion, decision.targetVersion = true, rolling.FromVersion, rolling.TargetVersion
		decision.executionID = rolling.ExecutionID
		decision.partition = rolling.CurrentPartition
		decision.failed, decision.completed = rolling.Failure != nil, rolling.CompletedAt != nil
		if rolling.Inputs != nil {
			decision.inputs, decision.hasInputs = *rolling.Inputs, true
		}
		if rolling.StartedAt != nil {
			decision.startedAt = rolling.StartedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	return decision
}

var errScaleDownChanged = errors.New("cluster changed before scale down")

type scaleDownAction uint8

const (
	requireSameOperation scaleDownAction = iota
	finishTwoToOne
)

func (action scaleDownAction) permitsLock(before, live *openbaov1alpha1.OperationLockStatus) bool {
	// Backups do not change the voter pool. Only the confirmed count patch
	// can cross backup attempts or a new restore reservation before the hold.
	if action == finishTwoToOne && (before == nil || before.Operation == openbaov1alpha1.ClusterOperationBackup) {
		return live == nil || live.Operation == openbaov1alpha1.ClusterOperationBackup ||
			live.Operation == openbaov1alpha1.ClusterOperationRestore
	}
	return portworkload.SameOperation(before, live)
}

// Recheck the decision even when the generation is unchanged. Restore takes
// the operation lock before it records the hold annotation.
func (r *infraReconciler) currentScaleDownCluster(
	ctx context.Context, observed *openbaov1alpha1.OpenBaoCluster, action scaleDownAction,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.infraReader().Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errScaleDownChanged
		}
		return nil, infraReadError(fmt.Errorf("read current cluster before scale down: %w", err))
	}
	if observed.UID == "" || current.UID != observed.UID ||
		!current.DeletionTimestamp.IsZero() || current.Status.Initialized != observed.Status.Initialized || current.Spec.Paused ||
		current.Annotations[constants.AnnotationRestoreHold] != "" ||
		(current.Status.BreakGlass != nil && current.Status.BreakGlass.Active) {
		return nil, errScaleDownChanged
	}
	// Compare the accepted population on both sides. A request to
	// reduce it can remain pending for the full rolling attempt.
	current = upgrade.RollingExecution(current)
	// Only the pass that removed the second voter can finish the same
	// decrement across a spec edit. It writes no template or configuration.
	if (current.Generation != observed.Generation && action != finishTwoToOne) ||
		current.Spec.Replicas != observed.Spec.Replicas ||
		!action.permitsLock(observed.Status.OperationLock, current.Status.OperationLock) ||
		r.scaleDownDecision(current) != r.scaleDownDecision(observed) {
		return nil, errScaleDownChanged
	}
	if err := upgrade.ValidateUpgradeTargetVersion(logr.Discard(), current.Status.CurrentVersion, current.Spec.Version); err != nil {
		return nil, err
	}
	return current, nil
}

func (r *infraReconciler) checkTopology(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	_, err := r.readTopology(ctx, cluster)
	return err
}
func (r *infraReconciler) readTopology(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error) {
	return r.currentScaleDownCluster(ctx, cluster, requireSameOperation)
}
