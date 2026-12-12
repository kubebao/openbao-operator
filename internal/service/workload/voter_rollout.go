package workload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	deferredVoterTemplate = "deferred:"
	voterRetryHoldValue   = "true"
)

// prepareVoterTemplateRollout freezes the live partition before publishing a
// changed template. The template digest uses the rendered input, avoiding API
// defaults and detecting field removals as well as additions.
func (m *Manager) prepareVoterTemplateRollout(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, existing, desired *appsv1.StatefulSet) error {
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate {
		return nil
	}
	if err := m.guardReadPoolOnWithdrawal(ctx, cluster, existing, desired); err != nil {
		return err
	}
	// A version change can also grow a single voter into a managed rollout.
	// Publish its fingerprint in the same apply as the new voter count.
	growing := pendingVersionUpgrade(cluster) && desired.Spec.Replicas != nil && *desired.Spec.Replicas > 1
	if existing.Spec.Replicas == nil || (*existing.Spec.Replicas <= 1 && !growing) {
		return nil
	}
	if spec.RestartAt != nil {
		preserveFrozenVoterRestart(cluster, existing, desired)
	}
	data, err := json.Marshal(desired.Spec.Template)
	if err != nil {
		return err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(data))
	if accepted, err := m.prepareMatchingVoterTemplate(ctx, cluster, existing, desired, fingerprint); err != nil || accepted {
		return err
	}
	previous := existing.Annotations[constants.AnnotationVoterRolloutTemplate]
	if cluster.Status.Upgrade != nil && cluster.Status.Upgrade.Failure != nil {
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterRetryHold, voterRetryHoldValue); err != nil {
			return err
		}
		desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
		return nil
	}
	// An idle BlueGreen -> RollingUpdate switch must retain the promoted Pods
	// when their OnDelete template already differed before the switch.
	if isIdlePromotedVoterTemplate(cluster, existing, desired) {
		if err := m.deferPromotedVoterTemplate(ctx, cluster, existing, fingerprint); err != nil {
			return err
		}
		desired.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
		return nil
	}
	// Raising a partition during replacement can recreate an already-upgraded
	// Pod from currentRevision, implicitly downgrading it. Keep the old rollout
	// and its config intact until it finishes before publishing a new template.
	if cluster.Status.Upgrade != nil || (previous != "" && existing.Status.ObservedGeneration < existing.Generation) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	if existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" ||
		(existing.Status.CurrentRevision != "" && existing.Status.UpdateRevision != "" && existing.Status.CurrentRevision != existing.Status.UpdateRevision) {
		if previous == "" && publishedVersionUpgrade(cluster, existing) {
			return m.restoreFrozenVoterPublication(ctx, cluster, existing, desired, fingerprint)
		}
		return m.prepareVoterTemplateCorrection(ctx, cluster, existing, desired, fingerprint)
	}
	if err := m.lockVoterPartition(ctx, cluster, existing); err != nil {
		return err
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	return nil
}

// Older operators could freeze a version upgrade without a fingerprint. Only
// restore its markers before the first replacement, when API defaulting and
// admission produce the exact template that is already on the StatefulSet.
func (m *Manager) restoreFrozenVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	version := existing.Annotations[constants.AnnotationVoterTemplateVersion]
	if existing.DeletionTimestamp != nil || existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" ||
		(version != "" && version != cluster.Spec.Version) || !votersFrozenAtCurrentRevision(existing) ||
		desired.Spec.Replicas == nil || *desired.Spec.Replicas != *existing.Spec.Replicas || cluster.Spec.Replicas != *existing.Spec.Replicas ||
		image == "" || image != existing.Annotations[constants.AnnotationResolvedMainImage] ||
		!resourceownership.HasManagedControllerOwnerProof(existing, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	candidate := existing.DeepCopy()
	candidate.Spec.Template = *desired.Spec.Template.DeepCopy()
	patch := client.MergeFromWithOptions(existing, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, candidate, patch, client.DryRunAll); err != nil {
		return fmt.Errorf("check frozen voter template before restoring publication markers: %w", err)
	}
	if !apiequality.Semantic.DeepEqual(candidate.Spec.Template, existing.Spec.Template) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	// Publish only the missing markers against the version we compared. A
	// normal apply would fetch a new resource version and could overwrite a
	// concurrent template change. Reconcile the remaining fields next time.
	marked := existing.DeepCopy()
	marked.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	marked.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	if err := m.client.Patch(ctx, marked, patch, client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return fmt.Errorf("restore frozen voter publication markers: %w", err)
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

func (m *Manager) lockVoterPartition(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) error {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return err
	}
	if live.UID != existing.UID || live.ResourceVersion != existing.ResourceVersion {
		return apierrors.NewConflict(appsv1.Resource("statefulsets"), live.Name, fmt.Errorf("StatefulSet changed before locking voter template"))
	}
	if err := resourceownership.RequireOwnerProof("lock voter template rollout", live, cluster); err != nil {
		return err
	}
	partition := frozenVoterPartition(cluster, existing)
	locked := live.DeepCopy()
	locked.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	if locked.Spec.UpdateStrategy.RollingUpdate == nil {
		locked.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
	}
	locked.Spec.UpdateStrategy.RollingUpdate.Partition = &partition
	delete(locked.Annotations, constants.AnnotationVoterRolloutObservation)
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, locked.Spec.UpdateStrategy) || live.Annotations[constants.AnnotationVoterRolloutObservation] != "" {
		if err := m.client.Patch(ctx, locked, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
			return fmt.Errorf("lock voter partition before changing template: %w", err)
		}
		*existing = *locked.DeepCopy()
	}
	return nil
}

// The read pool can finish restarting or start draining while the upgrade is
// frozen. Keep the published voter restart and fingerprint all other changes.
func preserveFrozenVoterRestart(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) {
	published := publishedVersionUpgrade(cluster, existing) && votersFrozenAtCurrentRevision(existing)
	if !published && !needsFrozenVoterRefresh(cluster, existing) {
		return
	}
	if restartAt, ok := existing.Spec.Template.Annotations[constants.AnnotationRestartAt]; ok {
		desired.Spec.Template.Annotations[constants.AnnotationRestartAt] = restartAt
	} else {
		delete(desired.Spec.Template.Annotations, constants.AnnotationRestartAt)
	}
}

func (m *Manager) prepareMatchingVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) (bool, error) {
	previous := existing.Annotations[constants.AnnotationVoterRolloutTemplate]
	if previous != fingerprint && previous != deferredVoterTemplate+fingerprint {
		return false, nil
	}
	// A publication failure can leave a hold for a template that never reached
	// the StatefulSet. Rebind it on revert, keeping OnDelete so guarded repair
	// can finish the published template before any pending scale.
	if repair := existing.Annotations[constants.AnnotationVoterTemplateRepair]; repair != "" && repair != fingerprint {
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, fingerprint); err != nil {
			return false, err
		}
	}
	if !voterTemplateScaleAllowed(cluster, existing, desired, fingerprint) {
		return false, nil
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = existing.Annotations[constants.AnnotationVoterRolloutTemplate]
	return true, nil
}

func voterTemplateScaleAllowed(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) bool {
	current := *existing.Spec.Replicas
	if cluster.Spec.Replicas == current {
		return true
	}
	// A matching template can record a new generation without shrinking the
	// set, releasing a frozen voter or discarding a retry's Raft observation.
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas == current &&
		(voterRetryHeld(cluster, existing) || needsFrozenVoterRefresh(cluster, existing)) {
		return true
	}
	if existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		return false
	}
	if existing.Status.CurrentRevision == existing.Status.UpdateRevision {
		return true
	}
	// Only the next prepared decrement can use the published version template.
	return cluster.Spec.Replicas < current && desired.Spec.Replicas != nil && *desired.Spec.Replicas == current-1 &&
		existing.Annotations[constants.AnnotationVoterRolloutTemplate] == fingerprint &&
		publishedVersionUpgrade(cluster, existing) && votersFrozenAtCurrentRevision(existing)
}

func publishedVersionUpgrade(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return pendingVersionUpgrade(cluster) &&
		sts.Annotations[constants.AnnotationClusterGeneration] == strconv.FormatInt(cluster.Generation, 10)
}

// A later edit can invalidate the generation without changing the owner of
// the published version rollout. Only AdminOps can release those voters.
func voterTemplateChangesVersion(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	version := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	return version != "" && cluster.Status.CurrentVersion != "" && !semver.SameVersion(version, cluster.Status.CurrentVersion)
}

// A frozen version change has two revisions but no replacements. Let the
// prepared scale-down finish so AdminOps can validate the final voter count.
func votersFrozenAtCurrentRevision(sts *appsv1.StatefulSet) bool {
	return voterPartitionFrozen(sts) && allReplicasCurrentAndReady(sts)
}

func allReplicasCurrentAndReady(sts *appsv1.StatefulSet) bool {
	return sts.Status.ReadyReplicas == *sts.Spec.Replicas && sts.Status.CurrentReplicas == *sts.Spec.Replicas
}

func voterPartitionFrozen(sts *appsv1.StatefulSet) bool {
	current := *sts.Spec.Replicas
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	return sts.Annotations[constants.AnnotationVoterRetryHold] == "" &&
		sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType &&
		rolling != nil && rolling.Partition != nil && *rolling.Partition >= current &&
		sts.Status.ObservedGeneration >= sts.Generation && sts.Status.Replicas == current && sts.Status.UpdatedReplicas == 0
}

func isIdlePromotedVoterTemplate(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) bool {
	// Strategy-only rendering can change the configuration hash. A settled
	// promoted workload can still be frozen at its published voter count;
	// every Pod is at currentRevision, so the full partition preserves it.
	promoted := cluster.Status.BlueGreen
	settledPromotion := promoted != nil && promoted.Phase == openbaov1alpha1.PhaseIdle && promoted.BlueRevision != "" &&
		existing.Name == cluster.Name+"-"+promoted.BlueRevision && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		*existing.Spec.Replicas == cluster.Spec.Replicas && existing.Status.ObservedGeneration >= existing.Generation &&
		existing.Status.Replicas == *existing.Spec.Replicas && existing.Status.CurrentReplicas == *existing.Spec.Replicas &&
		existing.Status.ReadyReplicas == *existing.Spec.Replicas
	return cluster.Status.Upgrade == nil && existing.Annotations[constants.AnnotationVoterTemplateRepair] == "" &&
		!strings.HasPrefix(existing.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate) &&
		existing.Annotations[constants.AnnotationVoterRetryHold] == "" && existing.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType &&
		existing.Status.CurrentRevision != existing.Status.UpdateRevision &&
		(apiequality.Semantic.DeepDerivative(desired.Spec.Template, existing.Spec.Template) || settledPromotion)
}

// Persist the deferred receipt with the full partition. A failed ConfigMap or
// template publication can then resume without releasing the promoted Pods.
func (m *Manager) deferPromotedVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, fingerprint string) error {
	if err := resourceownership.RequireOwnerProof("defer promoted voter template", existing, cluster); err != nil {
		return err
	}
	locked := existing.DeepCopy()
	partition := frozenVoterPartition(cluster, existing)
	locked.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	if locked.Annotations == nil {
		locked.Annotations = map[string]string{}
	}
	locked.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	delete(locked.Annotations, constants.AnnotationVoterRolloutObservation)
	if err := m.client.Patch(ctx, locked, client.MergeFromWithOptions(existing, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return fmt.Errorf("defer promoted voter template: %w", err)
	}
	*existing = *locked.DeepCopy()
	return nil
}

// Stage a corrected template without raising an in-flight partition or allowing
// Kubernetes to advance on readiness alone. Guarded repairs own replacements
// until every voter has the requested template and fresh Raft health.
func (m *Manager) holdVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, annotation, value string) error {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return err
	}
	if live.UID != existing.UID || live.ResourceVersion != existing.ResourceVersion {
		return apierrors.NewConflict(appsv1.Resource("statefulsets"), live.Name, fmt.Errorf("StatefulSet changed before holding template repair"))
	}
	if err := resourceownership.RequireOwnerProof("hold voter template repair", live, cluster); err != nil {
		return err
	}
	held := live.DeepCopy()
	held.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	if held.Annotations == nil {
		held.Annotations = map[string]string{}
	}
	held.Annotations[annotation] = value
	if annotation == constants.AnnotationVoterTemplateRepair && held.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+value {
		// Activate the published template while a requested version or replica
		// count waits. OnDelete avoids recreating promoted Pods at currentRevision.
		held.Annotations[constants.AnnotationVoterRolloutTemplate] = value
	}
	delete(held.Annotations, constants.AnnotationVoterRolloutObservation)
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, held.Spec.UpdateStrategy) || !apiequality.Semantic.DeepEqual(live.Annotations, held.Annotations) {
		if err := m.client.Patch(ctx, held, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
			return err
		}
		*existing = *held.DeepCopy()
	}
	return nil
}

// VoterRolloutOwnsReplacements reports whether a separate restart must yield
// to an in-flight rollout or repair. Idle BlueGreen sets use OnDelete and
// can retain mixed revisions without a partition owner.
func VoterRolloutOwnsReplacements(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" || sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return true
	}
	return sts.Status.CurrentRevision != sts.Status.UpdateRevision && !blueGreenOnDelete(cluster, sts) && !frozenPromotedVoters(sts)
}

// A deferred promotion retains currentRevision under a full partition. The
// rollout reconciler leaves that partition in place until the next edit.
func frozenPromotedVoters(sts *appsv1.StatefulSet) bool {
	fingerprint, deferred := strings.CutPrefix(sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	return deferred && fingerprint != "" && sts.Annotations[constants.AnnotationVoterTemplateRepair] == "" &&
		sts.Spec.Replicas != nil && sts.Status.CurrentRevision != "" && sts.Status.UpdateRevision != "" &&
		sts.Status.CurrentRevision != sts.Status.UpdateRevision && votersFrozenAtCurrentRevision(sts)
}

func blueGreenOnDelete(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return IsBlueGreenStrategy(cluster) && sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType
}

// ReconcileVoterRollout advances ordinary template replacements after init and
// unseal reconciliation. Managed version upgrades retain their own partition owner.
func (m *Manager) ReconcileVoterRollout(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	if skipVoterRollout(cluster) {
		return recon.Result{}, nil
	}
	sts := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return recon.Result{}, nil
		}
		return recon.Result{}, err
	}
	return m.reconcilePublishedVoterRollout(ctx, logger, cluster, sts)
}

func (m *Manager) reconcilePublishedVoterRollout(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || (strings.HasPrefix(marker, deferredVoterTemplate) && sts.Annotations[constants.AnnotationVoterTemplateRepair] == "") {
		return recon.Result{}, nil
	}
	if publishedVersionUpgrade(cluster, sts) || voterTemplateChangesVersion(cluster, sts) {
		return recon.Result{}, nil // AdminOps owns the published version-change template.
	}
	if err := resourceownership.RequireOwnerProof("advance voter template rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	if sts.Spec.Replicas == nil || sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if *sts.Spec.Replicas <= 1 {
		return recon.Result{}, nil
	}
	// A pending template can include a scale request. Continue the published
	// rollout with its actual voter count, without applying the deferred spec.
	cluster = cluster.DeepCopy()
	cluster.Spec.Replicas = *sts.Spec.Replicas
	if sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		if sts.Annotations[constants.AnnotationVoterTemplateRepair] != marker {
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
		return m.reconcileVoterTemplateRepair(ctx, logger, cluster, sts)
	}
	partition := int32(0)
	if sts.Spec.UpdateStrategy.RollingUpdate != nil && sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
		partition = *sts.Spec.UpdateStrategy.RollingUpdate.Partition
	}
	if partition == 0 {
		return recon.Result{}, nil // No further voter can be released by this rollout.
	}
	next := int32(-1)
	for ordinal := *sts.Spec.Replicas - 1; ordinal >= 0; ordinal-- {
		pod := &corev1.Pod{}
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				return recon.Result{RequeueAfter: constants.RequeueShort}, nil
			}
			return recon.Result{}, err
		}
		if pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.UpdateRevision {
			next = ordinal
			break
		}
	}
	if next >= 0 {
		// Never raise an in-flight partition: a missing replacement must still
		// be created from the update revision rather than the previous template.
		if partition <= next {
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
		target := fmt.Sprintf("%s-%d", sts.Name, next)
		if err := m.CheckVoterRollout(ctx, logger, cluster, sts, target, true); err != nil {
			return m.voterRolloutHeld(logger, cluster, target, err)
		}
		partition = next
	} else {
		partition = 0
	}
	updated := sts.DeepCopy()
	updated.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	if err := m.client.Patch(ctx, updated, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return recon.Result{}, fmt.Errorf("advance voter template partition: %w", err)
	}
	logger.Info("Advanced voter template rollout", "statefulset", sts.Name, "partition", partition)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

func skipVoterRollout(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Spec.Paused || cluster.DeletionTimestamp != nil ||
		(cluster.Status.BreakGlass != nil && cluster.Status.BreakGlass.Active && cluster.Spec.BreakGlassAck != cluster.Status.BreakGlass.Nonce) ||
		!cluster.Status.Initialized || cluster.Status.Upgrade != nil ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate
}

func (m *Manager) voterRolloutHeld(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, target string, err error) (recon.Result, error) {
	if !errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{}, err
	}
	logger.Info("Holding voter template rollout", "target", target, "reason", err.Error())
	if m.recorder != nil {
		m.recorder.Eventf(cluster, nil, corev1.EventTypeNormal, constants.ReasonVoterRolloutWaiting,
			"ReconcileVoterRollout", "Holding replacement of %s: %s", target, err.Error())
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
