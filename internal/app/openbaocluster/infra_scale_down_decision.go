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

// Compare the intended pools and operation identity across live reads.
// Readiness observations and lock renewal timestamps can change independently.
type scaleDownDecision struct {
	voter, reader                         scaleDownPoolDecision
	strategy                              openbaov1alpha1.UpdateStrategyType
	readDrain, blueGreen, locked, rolling bool
	phase                                 openbaov1alpha1.BlueGreenPhase
	operationID, controllerRevision       string
	greenRevision                         string
	greenReplicas                         int32
	operation                             openbaov1alpha1.ClusterOperation
	holder, acquiredAt, restoreOrigin     string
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
	if lock := cluster.Status.OperationLock; lock != nil {
		decision.locked, decision.operation, decision.holder = true, lock.Operation, lock.Holder
		if lock.AcquiredAt != nil {
			decision.acquiredAt = lock.AcquiredAt.UTC().Format(time.RFC3339Nano)
		}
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

// Recheck the decision even when the generation is unchanged. Restore takes
// the operation lock before it records the hold annotation.
func (r *infraReconciler) currentScaleDownCluster(
	ctx context.Context, observed *openbaov1alpha1.OpenBaoCluster,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.infraReader().Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errScaleDownChanged
		}
		return nil, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("read current cluster before scale down: %w", err))
	}
	if observed.UID == "" || current.UID != observed.UID || current.Generation != observed.Generation ||
		!current.DeletionTimestamp.IsZero() || current.Status.Initialized != observed.Status.Initialized || current.Spec.Paused ||
		current.Annotations[constants.AnnotationRestoreHold] != "" ||
		(current.Status.BreakGlass != nil && current.Status.BreakGlass.Active) {
		return nil, errScaleDownChanged
	}
	decision := r.scaleDownDecision(current)
	if decision.operation == openbaov1alpha1.ClusterOperationRestore || decision != r.scaleDownDecision(observed) {
		return nil, errScaleDownChanged
	}
	if err := upgrade.ValidateUpgradeTargetVersion(logr.Discard(), current.Status.CurrentVersion, current.Spec.Version); err != nil {
		return nil, err
	}
	return current, nil
}

func (r *infraReconciler) checkScaleDown(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	_, err := r.currentScaleDownCluster(ctx, cluster)
	return err
}
