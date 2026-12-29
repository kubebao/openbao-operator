package bluegreen

import (
	"context"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func beginSteadyReadReplicaRestore(
	logger logr.Logger,
	status *openbaov1alpha1.BlueGreenStatus,
) {
	if status == nil {
		return
	}

	if greenRevision := status.GreenRevision; greenRevision != "" {
		status.BlueRevision = greenRevision
		status.BlueControllerRevision = ""
	}
	core.PromoteBlueGreenTarget(status)
	status.GreenRevision = ""
	status.ManualPromotionRequired = false
	core.ClearBlueGreenRollback(status)

	logger.Info("Blue/green cleanup complete; restoring steady read replicas before finalizing upgrade")
}

func (m *Manager) handlePhaseRestoringReadReplicas(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, error) {
	if cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, nil
	}
	desired := portworkload.DesiredReaders(cluster.Spec.ReadReplicas)
	if desired > 0 && !readersRestored(logger, desired, &cluster.Status) {
		return requeueAfterOutcome(constants.RequeueShort), nil
	}
	return m.finalizeCompletedBlueGreenUpgrade(ctx, logger, cluster, false)
}

func readersRestored(logger logr.Logger, desired int32, status *openbaov1alpha1.OpenBaoClusterStatus) bool {
	var ready, registered int32
	if readers := status.ReadReplicas; readers != nil {
		ready, registered = readers.ReadyReplicas, readers.RegisteredReplicas
	}
	pods := meta.IsStatusConditionTrue(status.Conditions, string(openbaov1alpha1.ConditionReadReplicasReady))
	serving := meta.IsStatusConditionTrue(status.Conditions, string(openbaov1alpha1.ConditionReadServingAvailable))
	membership := meta.IsStatusConditionTrue(status.Conditions, string(openbaov1alpha1.ConditionRaftMembershipReady))
	if ready == desired && registered == desired && pods && serving && membership {
		return true
	}
	logger.Info(
		"Waiting for steady read replicas to restore before finalizing blue/green upgrade",
		"desiredReadReplicas", desired,
		"readyReadReplicas", ready,
		"registeredReadReplicas", registered,
		"readReplicasReady", pods,
		"readServingAvailable", serving,
		"raftMembershipReady", membership,
	)
	return false
}
