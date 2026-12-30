package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func (s guardedStatefulSet) shrinking() bool {
	return s.sts != nil && s.sts.Spec.Replicas != nil && s.spec.Replicas < *s.sts.Spec.Replicas
}

var errRemovalUnconfirmed = errors.New("cannot confirm voter removal")

type poolChange uint8

const (
	publishPools poolChange = iota
	refreshVoters
	observeVoterDecrement
	reduceVoters
	reduceReaders
)

// assessPools orders changes to both pools without authorizing a Raft action.
// A frozen template must be revalidated at its published count. Otherwise
// recover interrupted removals before starting a new one, voters first.
func assessPools(voters, reads guardedStatefulSet, refreshOnly bool) poolChange {
	switch {
	case refreshOnly:
		return refreshVoters
	case voters.shrinking():
		return reduceVoters
	case !reads.shrinking():
		return publishPools
	case voters.sts != nil && voters.sts.Spec.Replicas != nil && voters.sts.Status.Replicas > *voters.sts.Spec.Replicas:
		return observeVoterDecrement
	default:
		return reduceReaders
	}
}

// An acknowledged removal commits only the count. Reassess the template
// and the other pool from fresh observations on the next pass.
func (r *infraReconciler) reducePool(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	target guardedStatefulSet,
) (recon.Result, error) {
	if err := r.checkTopology(ctx, cluster); err != nil {
		return recon.Result{}, err
	}
	if cluster.Status.Initialized && portworkload.CurrentReplicasReady(target.sts) {
		if _, err := configuration.Render(cluster, configuration.RenderOptions{}); err != nil {
			return recon.Result{}, r.mapManagerReconcileError(err)
		}
		if err := validateScaleDownWorkloadIdentity(cluster, target.sts); err != nil {
			return recon.Result{}, err
		}
	}
	next, voterRemoved, err := r.prepareReduction(ctx, cluster, target)
	if err != nil {
		return r.waitForScaleDown(ctx, logger, cluster, err, target.isReader())
	}
	target.spec.Replicas = next
	action := requireSameOperation
	if voterRemoved && target.spec.Replicas == 1 {
		action = finishTwoToOne
	}
	if err := r.patchPreparedDecrement(ctx, cluster, target, action); err != nil {
		return recon.Result{}, err
	}
	if err := r.grantScaleDownMaintenance(ctx, cluster); err != nil {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: infraRequeueShort}, nil
}

// grantScaleDownMaintenance needs its own decision check. An acknowledged
// removal authorizes only the replica patch, and a hold authorizes nothing.
func (r *infraReconciler) grantScaleDownMaintenance(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Spec.Maintenance == nil || !cluster.Spec.Maintenance.Enabled {
		return nil
	}
	if err := r.checkTopology(ctx, cluster); err != nil {
		return err
	}
	if err := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); err != nil {
		return fmt.Errorf("reconcile maintenance during scale down: %w", err)
	}
	return nil
}

// An unconfirmed removal can wait for an administrator, who may need a
// maintenance grant. Other waits clear without direct changes.
func (r *infraReconciler) waitForScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, reason error, readReplica bool,
) (recon.Result, error) {
	if errors.Is(reason, errRemovalUnconfirmed) {
		if err := r.grantScaleDownMaintenance(ctx, cluster); err != nil {
			return recon.Result{}, err
		}
	}
	// Report an unverified key as the publication check does. The caller keeps
	// maintenance current for this error.
	if errors.Is(reason, portopenbao.ErrStaticUnsealSourceUnverified) {
		return recon.Result{}, r.mapManagerReconcileError(reason)
	}
	return scaleDownWait(logger, reason, readReplica)
}

func (r *infraReconciler) patchPreparedDecrement(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target guardedStatefulSet, action scaleDownAction,
) error {
	// Only this pass can prove the second voter's removal. Share the
	// conflict budget with transient reads, without repeating a Raft action.
	retryable := func(err error) bool {
		return ctx.Err() == nil && (apierrors.IsConflict(err) ||
			(action == finishTwoToOne && errors.Is(err, errTransientRead)))
	}
	return retry.OnError(retry.DefaultRetry, retryable, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		live, err := r.observeStatefulSet(ctx, cluster.Namespace, target.spec)
		if err != nil {
			return err
		}
		if !samePreparedWorkload(target.sts, live.sts) {
			return fmt.Errorf("StatefulSet %s changed during peer removal", target.sts.Name)
		}
		if err := resourceownership.RequireOwnerProof("scale workload StatefulSet", live.sts, cluster); err != nil {
			return err
		}
		if _, err := r.currentScaleDownCluster(ctx, cluster, action); err != nil {
			return err
		}
		return workloadsvc.PatchReplicas(ctx, r.deps.Kubernetes.Client, live.sts, target.spec.Replicas)
	})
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

func clearScaleDownError(cluster *openbaov1alpha1.OpenBaoCluster, reason string) {
	status := cluster.Status.Workload
	if status != nil && status.LastError != nil && status.LastError.Reason == reason {
		status.LastError = nil
	}
}

// Finish an interrupted removal or a published rollout before either pool
// changes again. The selected count can mask a pending reduction.
func (r *infraReconciler) prepareVoters(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	voters guardedStatefulSet, plan workloadsvc.VoterChange,
) (bool, error) {
	if voters.sts == nil || voters.sts.Spec.Replicas == nil {
		return false, nil
	}
	finishing := plan.Action == workloadsvc.FinishVoterRollout
	reduction := portworkload.RollingInputsFor(cluster).Replicas < *voters.sts.Spec.Replicas
	if reduction && (finishing || plan.PreparingUpgrade()) {
		if wait, err := r.recoverBeforeUpgrade(ctx, logger, cluster, voters.sts); wait || err != nil {
			return true, err
		}
	}
	if finishing || voters.shrinking() {
		wait, err := r.finishPublishedVoters(ctx, logger, cluster, voters)
		return finishing || wait, err
	}
	if !reduction {
		clearScaleDownError(cluster, constants.ReasonVoterStartupInputsMissing)
	}
	return false, nil
}

func (r *infraReconciler) finishPublishedVoters(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, voters guardedStatefulSet,
) (bool, error) {
	manager := r.newWorkloadManager().WithRecorder(r.deps.Events.Recorder)
	render := func() (string, error) {
		return configuration.Render(cluster, configuration.RenderOptions{})
	}
	checkRollout := func(content string, finishingRepair bool) (bool, error) {
		current, err := r.currentScaleDownCluster(ctx, cluster, requireSameOperation)
		if err != nil {
			return false, err
		}
		ready := finishingRepair
		if !ready {
			ready, err = r.publishedVoterInputsReady(ctx, current, &voters.sts.Spec.Template.Spec, content)
		}
		if ready && err == nil {
			clearScaleDownError(cluster, constants.ReasonVoterStartupInputsMissing)
		}
		return ready, err
	}
	result, err := manager.ReconcileVoterRolloutBeforeScaleDown(ctx, logger, cluster, voters.spec, voters.sts, render, checkRollout)
	if errors.Is(err, errScaleDownChanged) {
		return true, err
	}
	// A rollout hold precedes audit storage validation and may require
	// maintenance for recreation. An ownership pass may only record the UID.
	if result == workloadsvc.VoterScaleDownWaitForRollout {
		err = errors.Join(err, r.grantScaleDownMaintenance(ctx, cluster))
	}
	if err != nil {
		err = r.mapManagerReconcileError(err)
		if _, classified := operatorerrors.Reason(err); !classified {
			err = operatorerrors.WithReason(constants.ReasonVoterScaleDownCheckFailed, err)
		}
		return true, err
	}
	// Clear only this check's error. A wait ends the workload pass before
	// later reconcilers can run.
	clearScaleDownError(cluster, constants.ReasonVoterScaleDownCheckFailed)
	if result != workloadsvc.VoterScaleDownCheckSafety {
		return true, nil
	}
	// The StatefulSet can finish a rollout before Workload saves the
	// status clear. Recover it even if a separate safety check must wait.
	if workloadsvc.VoterRevisionsConverged(cluster, voters.sts) {
		clearScaleDownError(cluster, constants.ReasonVoterStartupInputsMissing)
	}
	return r.handleInterruptedScaleDown(ctx, logger, cluster, voters.sts, voters.spec.Replicas, false), nil
}

// guardAuditFileStorageScaleDown checks both templates before either pool can remove a new peer.
// The interrupted-decrement path does not apply templates and runs before this guard.
func (r *infraReconciler) guardAuditFileStorageScaleDown(cluster *openbaov1alpha1.OpenBaoCluster, sets ...guardedStatefulSet) error {
	if !slices.ContainsFunc(sets, guardedStatefulSet.shrinking) {
		return nil
	}
	if err := configuration.ValidateAuditFileStorage(cluster); err != nil {
		return fmt.Errorf("cannot prepare scale down with invalid audit file storage: %w", err)
	}
	manager := r.newWorkloadManager()
	for _, s := range sets {
		if s.spec.SkipReconciliation {
			// A draining read pool changes only the replica count and never applies a template.
			continue
		}
		if err := manager.ValidateAuditFileStorageTemplate(cluster, s.spec, s.sts); err != nil {
			return fmt.Errorf("cannot prepare scale down for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
		}
	}
	return nil
}

func (s guardedStatefulSet) isReader() bool {
	return s.spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica
}

// prepareReduction returns the count we can commit and whether this pass
// confirmed removal of a voting peer. Only the second voter needs that proof.
func (r *infraReconciler) prepareReduction(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target guardedStatefulSet,
) (int32, bool, error) {
	if !target.shrinking() || (target.isReader() && !cluster.Status.Initialized) {
		return target.spec.Replicas, false, nil
	}
	sts := target.sts
	current := *sts.Spec.Replicas
	if !portworkload.CurrentReplicasReady(sts) {
		return current, false, fmt.Errorf(
			"waiting for StatefulSet %s/%s to settle at %d replicas before next scale-down step",
			sts.Namespace, sts.Name, current)
	}
	next := current - 1
	victim := fmt.Sprintf("%s-%d", sts.Name, next)
	logger := log.FromContext(ctx).WithValues(
		"victim", victim, "currentReplicas", current, "desiredReplicas", target.spec.Replicas, "appliedReplicas", next)
	logger.Info("Preparing to remove one Raft peer")
	removed, err := r.removePeer(ctx, logger, cluster, target, current, next)
	if err != nil {
		return current, false, err
	}
	// One retained voter is not a majority of two. An absent peer cannot
	// show that an earlier pass committed the removal.
	if !target.isReader() && !removed && current == 2 {
		return current, false, fmt.Errorf(
			"%w: voter %s is absent, but the original two-voter majority is not confirmed; manual recovery is required",
			errRemovalUnconfirmed, victim)
	}
	return next, removed, nil
}

func (r *infraReconciler) removePeer(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	target guardedStatefulSet, current, next int32,
) (bool, error) {
	runtime := r.deps.ScaleDown
	if target.isReader() {
		if runtime.ReadReplicaRuntime == nil {
			return false, fmt.Errorf("read-replica scale-down runtime is not configured")
		}
		return false, runtime.ReadReplicaRuntime.PrepareReadReplicaScaleDown(ctx, logger, cluster, target.sts.Name, current, next,
			func(ctx context.Context) error { return r.checkRemovalTarget(ctx, cluster, target.sts) })
	}
	if runtime.Runtime == nil {
		return false, fmt.Errorf("scale-down runtime is not configured")
	}
	return runtime.Runtime.PrepareScaleDown(ctx, logger, cluster, target.sts.Name, current, next,
		func(ctx context.Context) error { return r.checkVoterRemoval(ctx, cluster, target.sts) })
}

// checkVoterRemoval runs immediately before each Raft change.
func (r *infraReconciler) checkVoterRemoval(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkVoterStartupInputs(ctx, cluster, target); err != nil {
		return err
	}
	return r.checkRemovalTarget(ctx, cluster, target)
}

// OrderedReady stops creating Pods and claims when one voter loses its
// mount. Repair only a reproducible serving key before waiting for the
// complete image inventory or storage for an upgrade.
func (r *infraReconciler) repairVoterMount(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) error {
	if sts.Status.ReadyReplicas >= *sts.Spec.Replicas {
		return nil
	}
	_, _, _, err := r.newWorkloadManager().ReadVoterRestartConfig(ctx, cluster, sts, func() (string, error) {
		if err := r.checkTopology(ctx, cluster); err != nil {
			return "", err
		}
		return configuration.Render(cluster, configuration.RenderOptions{})
	})
	return err
}

// A retained voter must be able to restart with its own inputs. This check can
// restore a missing configuration or completed marker, so it needs authority first.
func (r *infraReconciler) checkVoterStartupInputs(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkTopology(ctx, cluster); err != nil {
		return err
	}
	pod, content, ready, err := r.newWorkloadManager().ReadVoterRestartConfig(ctx, cluster, target, func() (string, error) {
		return configuration.Render(cluster, configuration.RenderOptions{})
	})
	if err == nil && ready {
		ready, err = r.publishedVoterInputsReady(ctx, cluster, pod, content)
	}
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("waiting for the startup inputs of StatefulSet %s/%s", target.Namespace, target.Name)
	}
	return nil
}

// checkRemovalTarget verifies the static key and the live pool, then checks restore authority last.
func (r *infraReconciler) publishedVoterInputsReady(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.PodSpec, content string,
) (bool, error) {
	ready, err := r.newBootstrapManager(nil).PublishedVoterInputsReady(ctx, cluster, pod, content)
	if errors.Is(err, operatorerrors.ErrPermanentPrerequisitesMissing) {
		return false, operatorerrors.WithReason(constants.ReasonVoterStartupInputsMissing, err)
	}
	return ready, err
}

func (r *infraReconciler) checkRemovalTarget(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkStaticUnsealSource(ctx, cluster, target); err != nil {
		return err
	}
	live := &appsv1.StatefulSet{}
	if err := r.infraReader().Get(ctx, client.ObjectKeyFromObject(target), live); err != nil {
		return fmt.Errorf("read StatefulSet before peer removal: %w", err)
	}
	if !samePreparedWorkload(target, live) || !portworkload.CurrentReplicasReady(live) ||
		live.Status.CurrentRevision != target.Status.CurrentRevision || live.Status.UpdateRevision != target.Status.UpdateRevision ||
		live.Status.UpdatedReplicas != target.Status.UpdatedReplicas {
		return fmt.Errorf("StatefulSet %s/%s changed before peer removal", target.Namespace, target.Name)
	}
	if err := validateScaleDownWorkloadIdentity(cluster, live); err != nil {
		return err
	}
	return r.checkTopology(ctx, cluster)
}

// checkStaticUnsealSource applies the publication check to a pool that loses a
// peer. Publication would otherwise stop only after the removal.
func (r *infraReconciler) checkStaticUnsealSource(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	existing := target
	if reads := r.computeReadReplicaStatefulSetSpec(cluster, "", ""); reads.SkipReconciliation && reads.Name == target.Name {
		// A draining read pool never applies a template, so its own mount does
		// not matter. The voters still publish theirs before the drain ends.
		existing = nil
	}
	return r.newWorkloadManager().CheckStaticUnsealSource(ctx, cluster, target.Name, existing)
}

// recordLegacyReadOwner makes a read pool from an earlier release eligible for
// maintenance revocation and ownership checks before either pool loses a peer.
// After it records the owner, the next pass must observe the pool again.
func (r *infraReconciler) recordLegacyReadOwner(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, voters, reads guardedStatefulSet,
) error {
	if !cluster.Status.Initialized || reads.sts == nil || (!voters.shrinking() && !reads.shrinking()) {
		return nil
	}
	if _, recorded := reads.sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; recorded {
		return nil
	}
	if err := r.newWorkloadManager().RecordLegacyOwner(ctx, cluster, reads.sts); err != nil {
		return err
	}
	return errScaleDownChanged
}

// Missing startup inputs need an administrator, so report them in status.
func scaleDownWait(logger logr.Logger, err error, readReplica bool) (recon.Result, error) {
	if reason, _ := operatorerrors.Reason(err); reason == constants.ReasonVoterStartupInputsMissing {
		return recon.Result{}, err
	}
	return scaleDownWaitResult(logger, err, readReplica), nil
}

func scaleDownWaitResult(logger logr.Logger, err error, readReplica bool) recon.Result {
	if operatorerrors.IsPermanent(err) && errors.Is(err, operatorerrors.ErrPermanentPrerequisitesMissing) {
		logger.Info("Scale down requires user intervention", "readReplica", readReplica, "reason", err.Error())
		return recon.Result{}
	}
	logger.Info("Scale down safety check blocked reconciliation", "readReplica", readReplica, "reason", err.Error())
	return recon.Result{RequeueAfter: infraRequeueShort}
}
