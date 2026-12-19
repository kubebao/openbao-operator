package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func (pool guardedStatefulSet) shrinking() bool {
	return pool.found && pool.sts.Spec.Replicas != nil && pool.spec.Replicas < *pool.sts.Spec.Replicas
}

// Change one replica count without publishing pending configuration. Finish
// an interrupted peer removal in either pool before starting another one.
func (r *infraReconciler) reconcileReduction(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	voters, readers guardedStatefulSet) (recon.Result, error) {
	if voters.shrinking() && r.handleInterruptedScaleDown(ctx, logger, cluster, voters.sts, voters.spec.Replicas, false) {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if resumed, err := r.prepareReaderReduction(ctx, logger, cluster, voters, readers); err != nil {
		return scaleDownWaitResult(logger, err, true), nil
	} else if resumed {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if voters.shrinking() {
		return r.reducePool(ctx, logger, cluster, voters.sts, voters.spec.Replicas, false)
	}
	if voters.found && voters.sts.Spec.Replicas != nil && voters.sts.Status.Replicas > *voters.sts.Spec.Replicas {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	return r.reducePool(ctx, logger, cluster, readers.sts, readers.spec.Replicas, true)
}

// Finish a proven removal first. Autopilot can also remove an unavailable
// reader while its image fails to pull. Restoring the template at the live
// count is independent of membership and never clears a blocked decrement.
func (r *infraReconciler) prepareReaderReduction(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	voters, readers guardedStatefulSet) (bool, error) {
	var blocked error
	if readers.shrinking() {
		var resumed bool
		resumed, blocked = r.resumeRemovedPeerScaleDown(ctx, logger, cluster, readers.sts, readers.spec.Replicas, true)
		if resumed {
			return true, nil
		}
	}
	if !voters.found || !workloadsvc.ReaderWithdrawalRequested(cluster, voters.sts, readers.spec.Image) {
		return false, blocked
	}
	if r.deps.Kubernetes.APIReader == nil {
		return false, fmt.Errorf("reader image withdrawal requires the API reader")
	}
	if !readers.found {
		readers.sts = nil
	} else if _, stamped := readers.sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; !stamped {
		return true, r.stampLegacyPool(ctx, cluster, readers.sts)
	}
	manager := r.newWorkloadManager().WithRaftMembershipReader(r.deps.ScaleDown.Membership)
	if err := manager.GuardReaderWithdrawal(ctx, logger, cluster, voters.sts, readers.sts, readers.spec); err != nil {
		return false, err
	}
	return false, blocked
}

// A metadata-only migration must finish before the withdrawal guard
// verifies the pool or the controller changes Raft membership.
func (r *infraReconciler) stampLegacyPool(ctx context.Context, cluster *api.OpenBaoCluster, target *appsv1.StatefulSet) error {
	live, err := r.currentReductionTarget(ctx, cluster, target, false, true)
	if err != nil {
		return err
	}
	before := live.DeepCopy()
	if err := resourceownership.SetOwnerUIDAnnotation(live, cluster); err != nil {
		return err
	}
	if err := r.deps.Kubernetes.Client.Patch(ctx, live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	return nil
}

// A successful RemoveRaftPeer in this pass can authorize the final 2-to-1 count
// across a backup reservation or a prepared restore. A repeat read cannot.
func (r *infraReconciler) reducePool(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	target *appsv1.StatefulSet, desired int32, read bool) (recon.Result, error) {
	// Record legacy ownership in a separate pass. Only a subsequent observation
	// of the stamped pool can authorize a membership change.
	if _, stamped := target.Annotations[constants.AnnotationOpenBaoOwnerUID]; !stamped {
		if err := r.stampLegacyPool(ctx, cluster, target); err != nil {
			return scaleDownWaitResult(logger, err, read), nil
		}
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if err := r.validateReduction(ctx, cluster, target); err != nil {
		return scaleDownWaitResult(logger, err, read), nil
	}
	var next int32
	var removed bool
	var err error
	if read {
		next, err = r.handleReadReplicaScaleDownSafety(ctx, cluster, desired, target)
	} else {
		next, removed, err = r.handleScaleDownSafety(ctx, cluster, desired, target)
	}
	if err != nil {
		return scaleDownWaitResult(logger, err, read), nil
	}
	finish := !read && *target.Spec.Replicas == 2 && next == 1
	// An absent peer does not prove a committed second-voter removal.
	if finish && !removed {
		logger.Info("Cannot confirm interrupted two-to-one voter removal. Manual recovery is required", "statefulset", target.Name)
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	retryable := func(err error) bool {
		return ctx.Err() == nil && (apierrors.IsConflict(err) || finish && errors.Is(err, errTransientRead))
	}
	err = retry.OnError(retry.DefaultRetry, retryable, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		live, err := r.currentReductionTarget(ctx, cluster, target, finish, false)
		if err != nil {
			return err
		}
		return patchResumedReplicaCount(ctx, r.deps.Kubernetes.Client, live, next)
	})
	if err != nil {
		return scaleDownWaitResult(logger, err, read), nil
	}
	if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		return r.grantReductionMaintenance(ctx, logger, cluster, target, next, read)
	}
	return recon.Result{RequeueAfter: infraRequeueShort}, nil
}

// A count patch may cross a reservation. Recheck authority before granting
// maintenance on the same StatefulSet at its newly published size.
func (r *infraReconciler) grantReductionMaintenance(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	target *appsv1.StatefulSet, next int32, read bool) (recon.Result, error) {
	updated := &appsv1.StatefulSet{}
	if err := r.deps.Kubernetes.APIReader.Get(ctx, client.ObjectKeyFromObject(target), updated); err != nil {
		return scaleDownWaitResult(logger, err, read), nil
	}
	if updated.UID != target.UID || updated.Spec.Replicas == nil || *updated.Spec.Replicas != next {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	checked, err := r.currentReductionTarget(ctx, cluster, updated, false, false)
	if err != nil {
		return scaleDownWaitResult(logger, err, read), nil
	}
	if checked.Annotations[constants.AnnotationMaintenance] != "true" {
		before := checked.DeepCopy()
		checked.Annotations[constants.AnnotationMaintenance] = "true"
		if err := r.deps.Kubernetes.Client.Patch(ctx, checked, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return recon.Result{}, err
		}
	}
	return recon.Result{RequeueAfter: infraRequeueShort}, nil
}

func (r *infraReconciler) validateReduction(ctx context.Context, observed *api.OpenBaoCluster, target *appsv1.StatefulSet) error {
	_, err := r.currentReductionTarget(ctx, observed, target, false, false)
	return err
}

func (r *infraReconciler) currentReductionTarget(ctx context.Context, observed *api.OpenBaoCluster,
	target *appsv1.StatefulSet, finish, legacy bool) (*appsv1.StatefulSet, error) {
	reader := r.deps.Kubernetes.APIReader
	if reader == nil {
		return nil, fmt.Errorf("scale down requires the API reader")
	}
	live := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(target), live); err != nil {
		return nil, classifyReadError(err)
	}
	if live.UID == "" || live.ResourceVersion == "" || !samePreparedWorkload(target, live) {
		return nil, fmt.Errorf("scale-down workload changed")
	}
	if legacy {
		// samePreparedWorkload deliberately ignores status. Recheck convergence
		// on the resource version used for the metadata patch.
		if live.Spec.Replicas == nil || !statefulSetSettledAtReplicas(live, *live.Spec.Replicas) ||
			live.Status.CurrentRevision == "" || live.Status.CurrentRevision != live.Status.UpdateRevision {
			return nil, fmt.Errorf("waiting for the legacy StatefulSet to settle")
		}
		_, stamped := live.Annotations[constants.AnnotationOpenBaoOwnerUID]
		if stamped || live.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator ||
			live.Labels[constants.LabelOpenBaoCluster] != observed.Name ||
			!resourceownership.HasExactControllerOwnerReference(live, observed, api.GroupVersion.WithKind("OpenBaoCluster")) {
			return nil, fmt.Errorf("cannot verify the legacy StatefulSet owner")
		}
	} else if err := resourceownership.RequireManagedControllerOwnerProof("scale workload StatefulSet", live, observed,
		api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return nil, err
	}
	current := &api.OpenBaoCluster{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return nil, classifyReadError(err)
	}
	if err := r.validateReductionAuthority(observed, current, finish); err != nil {
		return nil, err
	}
	return live, nil
}

func (r *infraReconciler) validateReductionAuthority(observed, current *api.OpenBaoCluster, finish bool) error {
	if observed.UID == "" || current.UID != observed.UID || !current.DeletionTimestamp.IsZero() ||
		current.Status.Initialized != observed.Status.Initialized || current.Spec.Paused ||
		current.Annotations[constants.AnnotationRestoreHold] != "" ||
		current.Status.BreakGlass != nil && current.Status.BreakGlass.Active ||
		current.Spec.Replicas != observed.Spec.Replicas || !finish && current.Generation != observed.Generation {
		return fmt.Errorf("scale-down target or authority changed")
	}
	before, after := r.scaleDownResumeDecision(observed), r.scaleDownResumeDecision(current)
	if finish && (!before.locked || before.operation == api.ClusterOperationBackup) &&
		(!after.locked || after.operation == api.ClusterOperationBackup || after.operation == api.ClusterOperationRestore) {
		after.locked, after.operation, after.holder, after.acquiredAt = before.locked, before.operation, before.holder, before.acquiredAt
	}
	if after.operation == api.ClusterOperationRestore || after != before || after.voter.skip {
		return fmt.Errorf("scale-down decision or operation changed")
	}
	return upgrade.ValidateUpgradeTargetVersion(logr.Discard(), current.Status.CurrentVersion, current.Spec.Version)
}

// A status write or an unrelated annotation can change the resource version.
// The patch uses that fresh version and changes only the replica count.
func samePreparedWorkload(prepared, live *appsv1.StatefulSet) bool {
	return live != nil && live.DeletionTimestamp.IsZero() &&
		equality.Semantic.DeepEqual(scaleDownMetadata(prepared), scaleDownMetadata(live)) &&
		equality.Semantic.DeepEqual(prepared.Spec, live.Spec)
}

func scaleDownMetadata(sts *appsv1.StatefulSet) metav1.ObjectMeta {
	meta := sts.ObjectMeta
	meta.ResourceVersion, meta.ManagedFields = "", nil
	meta.Annotations = make(map[string]string)
	for k, v := range sts.Annotations {
		if strings.HasPrefix(k, "openbao.org/") {
			meta.Annotations[k] = v
		}
	}
	return meta
}
