package openbaocluster

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

func (r *infraReconciler) handleScaleDownSafety(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, desiredReplicas int32, currentSTS *appsv1.StatefulSet,
) (int32, bool, error) {
	if currentSTS.Spec.Replicas == nil {
		return desiredReplicas, false, nil
	}
	currentReplicas := *currentSTS.Spec.Replicas
	if desiredReplicas >= currentReplicas {
		return desiredReplicas, false, nil
	}
	if !statefulSetSettledAtReplicas(currentSTS, currentReplicas) {
		return currentReplicas, false, fmt.Errorf(
			"waiting for StatefulSet %s/%s to settle at %d replicas before next scale-down step",
			currentSTS.Namespace,
			currentSTS.Name,
			currentReplicas,
		)
	}

	if r.deps.ScaleDown.Runtime == nil {
		return currentReplicas, false, fmt.Errorf("scale-down runtime is not configured")
	}

	nextReplicas := currentReplicas - 1
	if nextReplicas < desiredReplicas {
		nextReplicas = desiredReplicas
	}

	victimOrdinal := currentReplicas - 1
	victimPodName := fmt.Sprintf("%s-%d", currentSTS.Name, victimOrdinal)

	logger := log.FromContext(ctx).WithValues(
		"victim", victimPodName,
		"currentReplicas", currentReplicas,
		"desiredReplicas", desiredReplicas,
		"appliedReplicas", nextReplicas,
	)
	logger.Info("Detected scale down operation; preparing safe replica decrement")

	removed, err := r.deps.ScaleDown.Runtime.PrepareScaleDown(
		ctx, logger, cluster, currentSTS.Name, currentReplicas, nextReplicas,
		func(ctx context.Context) error { return r.validateVoterReduction(ctx, cluster, currentSTS) },
	)
	if err != nil {
		return currentReplicas, false, err
	}

	logger.Info("Safe scale down step prepared")
	return nextReplicas, removed, nil
}

// Recheck inputs before each Raft change, then check workload identity and
// restore authority last. A confirmed removal still needs its count patch if
// a dependency disappears after the Raft write.
func (r *infraReconciler) validateVoterReduction(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	pod, config, err := r.newWorkloadManager().ReadVoterRestartConfig(ctx, cluster, target)
	if err != nil {
		return err
	}
	if err := r.newBootstrapManager(nil).CheckPublishedVoterInputs(ctx, cluster, pod, config); err != nil {
		return err
	}
	live, err := r.currentReductionTarget(ctx, cluster, target, false, false)
	if err != nil {
		return err
	}
	if !statefulSetSettledAtReplicas(live, *target.Spec.Replicas) ||
		live.Status.CurrentRevision != target.Status.CurrentRevision || live.Status.UpdateRevision != target.Status.UpdateRevision ||
		live.Status.UpdatedReplicas != target.Status.UpdatedReplicas {
		return fmt.Errorf("voter rollout changed during scale down")
	}
	return nil
}
func (r *infraReconciler) handleReadReplicaScaleDownSafety(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, desiredReplicas int32, currentSTS *appsv1.StatefulSet) (int32, error) {
	if currentSTS.Spec.Replicas == nil {
		return desiredReplicas, nil
	}
	currentReplicas := *currentSTS.Spec.Replicas
	if desiredReplicas >= currentReplicas {
		return desiredReplicas, nil
	}
	if !cluster.Status.Initialized {
		return desiredReplicas, nil
	}
	if !statefulSetSettledAtReplicas(currentSTS, currentReplicas) {
		return currentReplicas, fmt.Errorf(
			"waiting for StatefulSet %s/%s to settle at %d replicas before next read-replica scale-down step",
			currentSTS.Namespace,
			currentSTS.Name,
			currentReplicas,
		)
	}

	if r.deps.ScaleDown.ReadReplicaRuntime == nil {
		return currentReplicas, fmt.Errorf("read-replica scale-down runtime is not configured")
	}

	nextReplicas := currentReplicas - 1
	if nextReplicas < desiredReplicas {
		nextReplicas = desiredReplicas
	}

	victimOrdinal := currentReplicas - 1
	victimPodName := fmt.Sprintf("%s-%d", currentSTS.Name, victimOrdinal)

	logger := log.FromContext(ctx).WithValues(
		"victim", victimPodName,
		"currentReplicas", currentReplicas,
		"desiredReplicas", desiredReplicas,
		"appliedReplicas", nextReplicas,
	)
	logger.Info("Detected read-replica scale down operation; preparing safe replica decrement")

	if err := r.deps.ScaleDown.ReadReplicaRuntime.PrepareReadReplicaScaleDown(ctx, logger, cluster, currentSTS.Name, currentReplicas, nextReplicas,
		func(ctx context.Context) error { return r.validateReduction(ctx, cluster, currentSTS) },
	); err != nil {
		return currentReplicas, err
	}

	logger.Info("Safe read-replica scale down step prepared")
	return nextReplicas, nil
}

func statefulSetSettledAtReplicas(sts *appsv1.StatefulSet, replicas int32) bool {
	if sts == nil {
		return false
	}
	if sts.Status.ObservedGeneration < sts.Generation {
		return false
	}
	if sts.Status.Replicas != replicas {
		return false
	}
	if sts.Status.ReadyReplicas != replicas {
		return false
	}
	return sts.Status.CurrentReplicas == replicas
}

func scaleDownWaitResult(logger logr.Logger, err error, readReplica bool) recon.Result {
	if operatorerrors.IsPermanent(err) && errors.Is(err, operatorerrors.ErrPermanentPrerequisitesMissing) {
		logger.Info("Scale down requires user intervention", "readReplica", readReplica, "reason", err.Error())
		return recon.Result{}
	}
	logger.Info("Scale down safety check blocked reconciliation", "readReplica", readReplica, "reason", err.Error())
	return recon.Result{RequeueAfter: infraRequeueShort}
}
