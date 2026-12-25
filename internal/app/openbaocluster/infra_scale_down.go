package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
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
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func (s guardedStatefulSet) shrinking() bool {
	return s.sts != nil && s.sts.Spec.Replicas != nil && s.spec.Replicas < *s.sts.Spec.Replicas
}

var errRemovalUnconfirmed = errors.New("cannot confirm voter removal")

type readPoolAction uint8

const (
	holdReadPool readPoolAction = iota
	resumeReadScaleDownOnly
	reconcileReads
)

// Decide before either pool prepares a new removal. A voter refresh must
// finish first. During a voter decrement we can still finish a reader write
// for an absent peer, but voter recovery needs every remaining read peer.
func planReadPool(voters, reads guardedStatefulSet, refreshOnly bool) readPoolAction {
	switch {
	case refreshOnly:
		return holdReadPool
	case !reads.shrinking() || voters.sts == nil || voters.sts.Spec.Replicas == nil:
		return reconcileReads
	case voters.shrinking() || voters.sts.Status.Replicas > *voters.sts.Spec.Replicas:
		return resumeReadScaleDownOnly
	default:
		return reconcileReads
	}
}

func (s guardedStatefulSet) staged(cluster *openbaov1alpha1.OpenBaoCluster, requested int32) bool {
	return cluster.Status.Initialized && s.sts != nil && s.spec.Replicas > requested
}

type scaleDownStep struct {
	target      *guardedStatefulSet
	replicaOnly bool
}

// Select one pool for the Raft step and the corresponding replica write.
func (r *infraReconciler) planScaleDown(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, voters, reads *guardedStatefulSet, action readPoolAction,
) (scaleDownStep, error) {
	if err := r.guardAuditFileStorageScaleDown(cluster, *voters, *reads); err != nil {
		return scaleDownStep{}, err
	}
	if err := r.recordLegacyReadOwner(ctx, cluster, *voters, *reads); err != nil {
		return scaleDownStep{}, err
	}
	var step scaleDownStep
	switch {
	case voters.shrinking():
		step.target = voters
	case action == reconcileReads && reads.shrinking():
		step.target = reads
	default:
		return step, nil
	}
	if err := r.checkScaleDown(ctx, cluster); err != nil {
		return scaleDownStep{}, err
	}
	target := step.target.sts
	if !cluster.Status.Initialized || voters.sts == nil || voters.spec.SkipReconciliation ||
		!statefulSetSettledAtReplicas(target, *target.Spec.Replicas) {
		return step, nil
	}
	content, err := configuration.Render(cluster, configuration.RenderOptions{})
	if err != nil {
		return scaleDownStep{}, err
	}
	// A later pass cannot prove the old majority with one voter left. Commit
	// that count first, just as when staging new HCL could block the write.
	twoToOne := step.target == voters && *target.Spec.Replicas == 2 && voters.spec.Replicas == 1
	if twoToOne || workloadsvc.VoterConfigChanged(voters.sts, content) {
		if err := validateScaleDownWorkloadIdentity(cluster, target); err != nil {
			return scaleDownStep{}, err
		}
		step.replicaOnly = true
	}
	return step, nil
}

// writeCountFirst reports whether the count must precede other changes. Raft
// no longer has the peer, so this check only orders the writes. A missing input,
// an unverified static key, or lost authority selects the count patch, which
// checks authority again.
// If an input disappears after this check, the next pass repeats it.
func (r *infraReconciler) writeCountFirst(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, step scaleDownStep, voters *appsv1.StatefulSet,
) bool {
	if step.replicaOnly || voters == nil || !cluster.Status.Initialized {
		return step.replicaOnly
	}
	err := r.checkVoterStartupInputs(ctx, cluster, voters)
	if err == nil {
		err = r.checkStaticUnsealSource(ctx, cluster, step.target.sts)
	}
	if err != nil {
		logger.Info("Writing the replica count before other changes", "statefulset", step.target.sts.Name, "reason", err.Error())
	}
	return err != nil
}

// Commit the prepared count on the accepted template. The next pass can
// stage the new configuration without stranding a removed peer.
func (r *infraReconciler) applyReplicaOnlyDecrement(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target guardedStatefulSet, action scaleDownAction,
) (recon.Result, error) {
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
	if err := r.checkScaleDown(ctx, cluster); err != nil {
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
		return patchReplicaDecrement(ctx, r.deps.Kubernetes.Client, live.sts, target.spec.Replicas)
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

func clearVoterStartupInputError(cluster *openbaov1alpha1.OpenBaoCluster) {
	status := cluster.Status.Workload
	if status != nil && status.LastError != nil && status.LastError.Reason == constants.ReasonVoterStartupInputsMissing {
		status.LastError = nil
	}
}

// Finish a published rollout or an interrupted decrement before preparing a
// new removal. Neither path publishes a pending template.
func (r *infraReconciler) reconcileBeforeVoterScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, voters guardedStatefulSet,
) (bool, error) {
	if !voters.shrinking() {
		// A frozen publication can mask a pending reduction. Use the actual
		// request before retiring the scale-down input check on withdrawal.
		if voters.sts != nil && voters.sts.Spec.Replicas != nil && cluster.Spec.Replicas >= *voters.sts.Spec.Replicas {
			clearVoterStartupInputError(cluster)
		}
		return false, nil
	}
	manager := r.newWorkloadManager().
		WithRaftMembershipReader(r.deps.ScaleDown.Membership).
		WithRecorder(r.deps.Events.Recorder)
	render := func() (string, error) {
		return configuration.Render(cluster, configuration.RenderOptions{})
	}
	checkRollout := func(content string, finishingRepair bool) (bool, error) {
		current, err := r.currentScaleDownCluster(ctx, cluster, requireSameOperation)
		if err != nil {
			return false, err
		}
		if finishingRepair {
			clearVoterStartupInputError(cluster)
			return true, nil
		}
		ready, err := r.newBootstrapManager(nil).PublishedVoterInputsReady(ctx, current, &voters.sts.Spec.Template.Spec, content)
		if errors.Is(err, operatorerrors.ErrPermanentPrerequisitesMissing) {
			return false, operatorerrors.WithReason(constants.ReasonVoterStartupInputsMissing, err)
		}
		if ready && err == nil {
			clearVoterStartupInputError(cluster)
		}
		return ready, err
	}
	result, err := manager.ReconcileVoterRolloutBeforeScaleDown(ctx, logger, cluster, voters.spec, voters.sts, render, checkRollout)
	if errors.Is(err, errScaleDownChanged) {
		return true, err
	}
	// A rollout hold precedes audit storage validation and may require
	// maintenance for recreation. An ownership pass may only record the UID.
	if result == workloadsvc.VoterScaleDownWaitForRollout &&
		cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		if syncErr := manager.ReconcileOwnedMaintenance(ctx, cluster); syncErr != nil {
			err = errors.Join(err, fmt.Errorf("reconcile maintenance during voter rollout: %w", syncErr))
		}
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
	if status := cluster.Status.Workload; status != nil && status.LastError != nil &&
		status.LastError.Reason == constants.ReasonVoterScaleDownCheckFailed {
		status.LastError = nil
	}
	if result != workloadsvc.VoterScaleDownCheckSafety {
		return true, nil
	}
	// The StatefulSet can finish a rollout before Workload saves the
	// status clear. Recover it even if a separate safety check must wait.
	if workloadsvc.VoterRevisionsConverged(cluster, voters.sts) {
		clearVoterStartupInputError(cluster)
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
		func(ctx context.Context) error { return r.checkVoterRemoval(ctx, cluster, currentSTS) },
	)
	if err != nil {
		return currentReplicas, false, err
	}
	// One retained voter is not a majority of two. An absent peer cannot show
	// that an earlier pass committed the removal.
	if !removed && currentReplicas == 2 && nextReplicas == 1 {
		return currentReplicas, false, fmt.Errorf(
			"%w: voter %s is absent, but the original two-voter majority is not confirmed; manual recovery is required",
			errRemovalUnconfirmed, victimPodName)
	}

	logger.Info("Safe scale down step prepared")
	return nextReplicas, removed, nil
}

// checkVoterRemoval runs immediately before each Raft change.
func (r *infraReconciler) checkVoterRemoval(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkVoterStartupInputs(ctx, cluster, target); err != nil {
		return err
	}
	return r.checkRemovalTarget(ctx, cluster, target)
}

// A retained voter must be able to restart with its own inputs. This check can
// restore a missing configuration or completed marker, so it needs authority first.
func (r *infraReconciler) checkVoterStartupInputs(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkScaleDown(ctx, cluster); err != nil {
		return err
	}
	pod, content, ready, err := r.newWorkloadManager().ReadVoterRestartConfig(ctx, cluster, target, func() (string, error) {
		return configuration.Render(cluster, configuration.RenderOptions{})
	})
	if err == nil && ready {
		ready, err = r.newBootstrapManager(nil).PublishedVoterInputsReady(ctx, cluster, pod, content)
	}
	if errors.Is(err, operatorerrors.ErrPermanentPrerequisitesMissing) {
		return operatorerrors.WithReason(constants.ReasonVoterStartupInputsMissing, err)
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
func (r *infraReconciler) checkRemovalTarget(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, target *appsv1.StatefulSet) error {
	if err := r.checkStaticUnsealSource(ctx, cluster, target); err != nil {
		return err
	}
	live := &appsv1.StatefulSet{}
	if err := r.infraReader().Get(ctx, client.ObjectKeyFromObject(target), live); err != nil {
		return fmt.Errorf("read StatefulSet before peer removal: %w", err)
	}
	if !samePreparedWorkload(target, live) || !statefulSetSettledAtReplicas(live, *target.Spec.Replicas) ||
		live.Status.CurrentRevision != target.Status.CurrentRevision || live.Status.UpdateRevision != target.Status.UpdateRevision ||
		live.Status.UpdatedReplicas != target.Status.UpdatedReplicas {
		return fmt.Errorf("StatefulSet %s/%s changed before peer removal", target.Namespace, target.Name)
	}
	if err := validateScaleDownWorkloadIdentity(cluster, live); err != nil {
		return err
	}
	return r.checkScaleDown(ctx, cluster)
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
		func(ctx context.Context) error { return r.checkRemovalTarget(ctx, cluster, currentSTS) },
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
