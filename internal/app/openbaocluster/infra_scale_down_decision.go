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
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

type scaleDownPoolDecision struct {
	name, revision string
	replicas       int32
	skip           bool
}

// Compare the intended pools across live reads. Readiness can change independently.
type scaleDownDecision struct {
	voter, reader                         scaleDownPoolDecision
	strategy                              openbaov1alpha1.UpdateStrategyType
	readDrain, blueGreen, rolling         bool
	phase                                 openbaov1alpha1.BlueGreenPhase
	operationID, controllerRevision       string
	greenRevision                         string
	greenReplicas                         int32
	restoreOrigin                         string
	fromVersion, targetVersion, startedAt string
	executionID                           string
	partition                             int32
}

func (r *infraReconciler) scaleDownDecision(cluster *openbaov1alpha1.OpenBaoCluster) scaleDownDecision {
	voter := r.computeStatefulSetSpec(logr.Discard(), cluster, "", "")
	reader := r.computeReadReplicaStatefulSetSpec(cluster, "", "")
	decision := scaleDownDecision{
		voter:         scaleDownPoolDecision{voter.Name, voter.Revision, voter.Replicas, voter.SkipReconciliation},
		strategy:      upgrade.EffectiveStrategy(cluster),
		readDrain:     applyOperationalReadReplicaStageDown(cluster, &reader),
		restoreOrigin: cluster.Annotations[constants.AnnotationRestoreOrigin],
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
	// A backup does not change the voter pool. If Raft confirmed removal of
	// the second voter, the count patch can finish as a backup starts or ends.
	// A new restore reservation also permits this patch until the hold appears.
	switch {
	case before == nil && live == nil:
		return true
	case before == nil:
		return action == finishTwoToOne && (live.Operation == openbaov1alpha1.ClusterOperationBackup ||
			live.Operation == openbaov1alpha1.ClusterOperationRestore)
	case live == nil:
		return action == finishTwoToOne && before.Operation == openbaov1alpha1.ClusterOperationBackup
	default:
		return live.Operation != openbaov1alpha1.ClusterOperationRestore && before.Operation == live.Operation &&
			before.Holder == live.Holder && before.AcquiredAt.Equal(live.AcquiredAt)
	}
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
		return nil, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("read current cluster before scale down: %w", err))
	}
	if observed.UID == "" || current.UID != observed.UID ||
		!current.DeletionTimestamp.IsZero() || current.Status.Initialized != observed.Status.Initialized || current.Spec.Paused ||
		current.Annotations[constants.AnnotationRestoreHold] != "" ||
		(current.Status.BreakGlass != nil && current.Status.BreakGlass.Active) {
		return nil, errScaleDownChanged
	}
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

func (r *infraReconciler) checkScaleDown(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	_, err := r.currentScaleDownCluster(ctx, cluster, requireSameOperation)
	return err
}
