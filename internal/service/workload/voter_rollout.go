package workload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	deferredVoterTemplate = portworkload.DeferredVoterTemplatePrefix
	voterRetryHoldValue   = "true"
)

// prepareVoterTemplateRollout protects the published voters before the caller
// writes the ConfigMap and StatefulSet. Hash the rendered template before API
// defaulting to detect field removals as well as additions.
func (m *Manager) prepareVoterTemplateRollout(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec,
	existing, desired *appsv1.StatefulSet,
) error {
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		existing.Spec.Replicas == nil || *existing.Spec.Replicas < 1 {
		return nil
	}
	if portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate {
		keepReversedVoterImage(cluster, existing, desired)
		return nil
	}
	if err := prepareLegacyVoterDigest(cluster, existing, desired); err != nil {
		return err
	}
	repairingOriginal, err := preparePrefixCorrection(cluster, existing, desired)
	if err != nil {
		return err
	}
	template := readVoterTemplate(existing)
	if err := m.guardReadPoolOnWithdrawal(ctx, cluster, template, desired); err != nil {
		return err
	}
	if spec.RestartAt != nil && (*existing.Spec.Replicas > 1 || cluster.Spec.Replicas > 1) {
		template.preserveFrozenVoterRestart(cluster, desired)
	}
	return m.prepareRollingTemplate(ctx, cluster, template, desired, repairingOriginal)
}

func (m *Manager) prepareRollingTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, repairingOriginal bool,
) error {
	existing := template.sts
	fingerprint, err := voterTemplateFingerprint(&desired.Spec.Template)
	if err != nil {
		return err
	}
	if held, err := prepareResolvedPromotion(cluster, existing, desired, fingerprint); err != nil || held {
		return err
	}
	promotion, err := m.idlePromotion(ctx, cluster, template, desired)
	if err != nil {
		return err
	}
	// A paused expansion can revalidate at one live voter. Its partition
	// protects a multi-voter target, so retain the rollout fingerprint.
	if *existing.Spec.Replicas == 1 && !template.holdsUpgradeGrowth(cluster) {
		handled, err := m.prepareSingleVoter(ctx, cluster, template, desired, fingerprint, promotion)
		if handled || err != nil {
			return err
		}
	}
	if repairingOriginal && template.repair == template.marker &&
		(template.marker == fingerprint || apiequality.Semantic.DeepEqual(existing.Spec.Template, desired.Spec.Template)) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	return m.prepareVoterPublication(ctx, cluster, template, desired, fingerprint, promotion)
}

// A single voter can adopt an ordinary change directly. A version
// change, promotion or interrupted expansion still needs its partition.
func (m *Manager) prepareSingleVoter(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string, promotion bool,
) (bool, error) {
	existing := template.sts
	if progress := cluster.Status.Upgrade; progress != nil {
		// A legacy or failed attempt might not project its original inputs.
		// Never publish the next version through an open partition.
		if progress.TargetVersion != "" && progress.TargetVersion != cluster.Spec.Version {
			return true, portworkload.ErrVoterTemplateRolloutPending
		}
		return true, nil
	}
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas > 1 {
		direct := !pendingVersionUpgrade(cluster) && !portworkload.NeedsVoterImageCheck(cluster, desired) &&
			!template.expandingHeldVoter(cluster) && portworkload.VoterPartition(existing) == 0
		return direct, nil
	}
	if portworkload.PrefixChangesImage(cluster, existing, desired) {
		return true, m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
	}
	if promotion {
		return false, nil
	}
	prepareSingleVoterChange(cluster, existing, desired, fingerprint)
	return template.marker != deferredVoterTemplate+fingerprint, nil
}

func voterTemplateFingerprint(template *corev1.PodTemplateSpec) (string, error) {
	data, err := json.Marshal(template)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (m *Manager) prepareVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string, promotion bool,
) error {
	existing := template.sts
	if template.expandingHeldVoter(cluster) {
		_, requested, err := m.heldVoterImages(ctx, existing, desired)
		if err != nil {
			return err
		}
		return m.prepareHeldVoterTemplate(ctx, cluster, existing, desired, fingerprint, requested)
	}
	action := template.planPublication(cluster, desired, fingerprint, promotion)
	if action == rebindVoterRepair {
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, fingerprint); err != nil {
			return err
		}
		// The patch can activate a deferred marker. Use the returned object
		// for both the scale decision and any subsequent write.
		template = readVoterTemplate(existing)
		action = template.planPublication(cluster, desired, fingerprint, false)
	}

	if template.needsHeldImageCheck(action) {
		if allowed, err := m.allowHeldVoterRepair(ctx, cluster, existing, desired, fingerprint); err != nil || !allowed {
			return err
		}
	}

	marker, err := m.applyVoterHold(ctx, cluster, template, desired, fingerprint, action)
	if err == nil {
		desired.Annotations[constants.AnnotationVoterRolloutTemplate] = marker
	}
	return err
}

func (m *Manager) applyVoterHold(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string, action voterPublicationAction,
) (string, error) {
	existing := template.sts
	switch action {
	case waitForVoterRollout:
		return "", portworkload.ErrVoterTemplateRolloutPending
	case keepVoterTemplate:
		return template.marker, m.keepBoundVoterDigest(ctx, cluster, template, desired)
	case holdVoterRetry:
		// Preserve the full partition until AdminOps checks the snapshot.
		if portworkload.SameServerVersion(cluster) && portworkload.VoterPartition(existing) >= *existing.Spec.Replicas {
			return fingerprint, nil
		}
		return fingerprint, m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterRetryHold, voterRetryHoldValue)
	case deferVoterPromotion:
		marker := deferredVoterTemplate + fingerprint
		return marker, m.deferPromotedVoterTemplate(ctx, cluster, existing, desired, marker)
	case freezeVoterPartition:
		if portworkload.PrefixChangesImage(cluster, existing, desired) {
			// Only AdminOps may release this image after the snapshot.
			fingerprint = deferredVoterTemplate + fingerprint
		}
		return fingerprint, m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
	case restoreVoterMarkers:
		return "", m.restoreFrozenVoterPublication(ctx, cluster, template, desired, fingerprint)
	case withdrawVoterUpgrade:
		return fingerprint, nil
	case activateDeferredVoterTemplate:
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, template.fingerprint); err != nil {
			return "", err
		}
		return "", portworkload.ErrVoterTemplateRolloutPending
	case repairVoterTemplate:
		if err := m.requireVoterTemplateRepair(ctx, template); err != nil {
			return "", err
		}
		return fingerprint, m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, fingerprint)
	default:
		return "", fmt.Errorf("unknown voter publication action %d", action)
	}
}

// Older operators could freeze a version upgrade without a fingerprint. Only
// restore its markers before the first replacement, when API defaulting and
// admission produce the exact template that is already on the StatefulSet.
func (m *Manager) restoreFrozenVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	existing := template.sts
	if existing.DeletionTimestamp != nil || template.repair != "" ||
		(template.version != "" && template.version != cluster.Spec.Version) || !template.frozenAtCurrentRevision() ||
		desired.Spec.Replicas == nil || *desired.Spec.Replicas != *existing.Spec.Replicas || cluster.Spec.Replicas != *existing.Spec.Replicas ||
		image == "" || image != template.image ||
		!resourceownership.HasManagedControllerOwnerProof(existing, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	candidate, err := m.previewTemplate(ctx, cluster, existing, desired)
	if err != nil {
		return err
	}
	if !apiequality.Semantic.DeepEqual(*candidate, existing.Spec.Template) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	// Only restore markers on the exact publication that passed the preview.
	marked := existing.DeepCopy()
	marked.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	marked.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	if err := resourceapply.PatchVoterRollout(ctx, m.client, existing, marked); err != nil {
		return fmt.Errorf("restore frozen voter publication markers: %w", err)
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

func (m *Manager) lockVoterPartition(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, partition int32,
) error {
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
	locked := portworkload.WithPartition(live, partition)
	// Converting a settled OnDelete set acquires a new lock. A divergent
	// OnDelete set already protects a retained BlueGreen revision.
	settled := live.Status.CurrentRevision != "" && live.Status.CurrentRevision == live.Status.UpdateRevision
	if portworkload.NeedsVoterImageCheck(cluster, desired) && portworkload.VoterPartition(live) == 0 &&
		(live.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType || settled) {
		metav1.SetMetaDataAnnotation(&locked.ObjectMeta, constants.AnnotationVoterPrefixHold, string(live.UID))
	}
	prepareLockedVoterAnnotations(locked, desired)
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, locked.Spec.UpdateStrategy) ||
		!apiequality.Semantic.DeepEqual(live.Annotations, locked.Annotations) {
		if err := resourceapply.PatchVoterRollout(ctx, m.client, live, locked); err != nil {
			return fmt.Errorf("lock voter partition before changing template: %w", err)
		}
		*existing = *locked.DeepCopy()
	}
	return nil
}

// The read pool can finish restarting or start draining while the upgrade is
// frozen. Keep the published voter restart and fingerprint all other changes.
func (v voterTemplate) preserveFrozenVoterRestart(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet) {
	published := v.publishedUpgrade(cluster) && v.frozenAtCurrentRevision()
	if !published && !v.needsFrozenRefresh(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)) {
		return
	}
	if restartAt, ok := v.sts.Spec.Template.Annotations[constants.AnnotationRestartAt]; ok {
		desired.Spec.Template.Annotations[constants.AnnotationRestartAt] = restartAt
	} else {
		delete(desired.Spec.Template.Annotations, constants.AnnotationRestartAt)
	}
}

func (v voterTemplate) scaleAllowed(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet) bool {
	current := *v.sts.Spec.Replicas
	if cluster.Spec.Replicas == current {
		return true
	}
	// A matching template can record a new generation without shrinking the
	// set, releasing a frozen voter or discarding a retry's Raft observation.
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas == current &&
		(v.retryHeld(cluster) || v.needsFrozenRefresh(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec))) {
		return true
	}
	if v.repair != "" {
		return false
	}
	if v.sts.Status.CurrentRevision == v.sts.Status.UpdateRevision {
		return true
	}
	// Publication can commit before the replica patch conflicts. Resume
	// growth only while the same upgrade still holds every target ordinal.
	return desired.Spec.Replicas != nil && *desired.Spec.Replicas == cluster.Spec.Replicas &&
		v.holdsUpgradeGrowth(cluster) && v.currentGeneration(cluster) && v.frozenAtCurrentRevision()
}

// Save the source digest with either partition lock. A retained BlueGreen
// revision has no prefix hold to identify the original image if publication
// stops before the new template reaches the API server.
func prepareLockedVoterAnnotations(locked, desired *appsv1.StatefulSet) {
	if source := desired.Annotations[constants.AnnotationVoterDigestSource]; source != "" {
		metav1.SetMetaDataAnnotation(&locked.ObjectMeta, constants.AnnotationVoterDigestSource, source)
	}
	delete(locked.Annotations, constants.AnnotationVoterRolloutObservation)
}

// Persist the deferred receipt with the full partition. A failed ConfigMap or
// template publication can then resume without releasing the promoted Pods.
func (m *Manager) deferPromotedVoterTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, marker string,
) error {
	if err := resourceownership.RequireOwnerProof("defer promoted voter template", existing, cluster); err != nil {
		return err
	}
	keepReversedVoterImage(cluster, existing, desired)
	locked := portworkload.WithPartition(existing, frozenVoterPartition(cluster, existing))
	if locked.Annotations == nil {
		locked.Annotations = map[string]string{}
	}
	locked.Annotations[constants.AnnotationVoterRolloutTemplate] = marker
	// The template still records its previous generation if publication fails.
	// Keep the request with the lock until the new template commits.
	locked.Annotations[constants.AnnotationVoterHandoffGeneration] = strconv.FormatInt(cluster.Generation, 10)
	prepareLockedVoterAnnotations(locked, desired)
	if err := resourceapply.PatchVoterRollout(ctx, m.client, existing, locked); err != nil {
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
	if annotation == constants.AnnotationVoterRetryHold {
		portworkload.RecordVoterRetryPartition(cluster, live, held)
	}
	if annotation == constants.AnnotationVoterTemplateRepair && held.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+value {
		// Activate the published template while a requested version or replica
		// count waits. OnDelete avoids recreating promoted Pods at currentRevision.
		held.Annotations[constants.AnnotationVoterRolloutTemplate] = value
	}
	delete(held.Annotations, constants.AnnotationVoterRolloutObservation)
	delete(held.Annotations, constants.AnnotationVoterPrefixHold)
	if annotation == constants.AnnotationVoterTemplateRepair {
		delete(held.Annotations, constants.AnnotationVoterPreviousImage)
	}
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, held.Spec.UpdateStrategy) || !apiequality.Semantic.DeepEqual(live.Annotations, held.Annotations) {
		if err := resourceapply.PatchVoterRollout(ctx, m.client, live, held); err != nil {
			return err
		}
		*existing = *held.DeepCopy()
	}
	return nil
}

// VoterRolloutOwnsReplacements reports whether a separate restart must yield.
// Even an incomplete publication can block a restart while revisions differ.
func VoterRolloutOwnsReplacements(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	template := readVoterTemplate(sts)
	if template.hasReplacementHold() {
		return true
	}
	return sts.Status.CurrentRevision != sts.Status.UpdateRevision &&
		!template.blueGreenOnDelete(cluster) && !template.frozenPromotion()
}

// A repair or retry can still own the voters after the revisions converge.
func (v voterTemplate) hasReplacementHold() bool {
	return v.repair != "" || v.retry != ""
}

func (v voterTemplate) blueGreenOnDelete(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen &&
		v.sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType
}

// workloadOwnsRollout selects ordinary rollouts and repairs. AdminOps keeps
// a published version change even after a later edit changes the generation.
func (v voterTemplate) workloadOwnsRollout(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if v.marker == "" || (v.deferred && v.repair == "") {
		return false
	}
	return !v.publishedUpgrade(cluster) && !v.changesVersion(cluster)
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
	template := readVoterTemplate(sts)
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 1 {
		return m.reconcileSingleVoterPartition(ctx, logger, cluster, sts)
	}
	if !template.workloadOwnsRollout(cluster) {
		return recon.Result{}, nil
	}
	if err := resourceownership.RequireOwnerProof("advance voter template rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if sts.Spec.Replicas == nil || sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return wait, nil
	}
	if *sts.Spec.Replicas <= 1 {
		return recon.Result{}, nil
	}
	if template.awaitingRepairTemplate() {
		return wait, nil
	}
	if template.repair == "" && (template.partition == nil || *template.partition == 0) {
		return recon.Result{}, nil
	}

	// A previously published configuration can still finish while a
	// prefix edit waits for publication. Check images once it is current.
	if portworkload.NeedsVoterImageCheck(cluster, sts) && template.currentGeneration(cluster) {
		state, err := portworkload.ComparePrefixRollout(cluster, sts, func(name string) (*corev1.Pod, error) {
			return m.voterPod(ctx, sts, name)
		})
		if err != nil || state != portworkload.PrefixUnchanged {
			return wait, err
		}
	}

	return m.activatePublishedVoter(ctx, logger, cluster, template)
}

func (m *Manager) activatePublishedVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
) (recon.Result, error) {
	sts := template.sts
	target, ordinal, err := m.nextVoterReplacement(ctx, template)
	if apierrors.IsNotFound(err) || errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if err != nil {
		return recon.Result{}, err
	}
	if target == nil && template.repair != "" {
		return m.finishVoterTemplateRepair(ctx, logger, cluster, sts)
	}
	if err := m.checkActivation(ctx, logger, cluster, sts, target); err != nil {
		return m.voterRolloutHeld(logger, cluster, target, err)
	}
	if template.repair != "" {
		if err := resourceapply.DeleteVoter(ctx, m.reader, m.client, sts, target); err != nil {
			return m.voterRolloutHeld(logger, cluster, target, err)
		}
		logger.Info("Replacing voter for corrected template", "pod", target.Name, "uid", target.UID)
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.advanceVoterPartition(ctx, logger, sts, ordinal)
}

// Check health using the published voter count. Recheck authority using
// the original request, which can include a pending capacity change.
func (m *Manager) checkActivation(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) error {
	observed := cluster.DeepCopy()
	observed.Spec.Replicas = *sts.Spec.Replicas
	action := voterDisruption{}
	if target != nil {
		action = voterDisruption{target: target.Name, targetUID: string(target.UID), replacing: true}
	}
	if err := m.checkVoterDisruption(ctx, logger, observed, sts, action); err != nil {
		return err
	}
	if sts.Spec.Template.Annotations[configHashAnnotation] != "" {
		if err := m.CheckVoterConfig(ctx, cluster, sts); err != nil {
			return err
		}
	}
	if m.checkTopology != nil {
		return m.checkTopology(ctx, cluster)
	}
	return nil
}

func (m *Manager) advanceVoterPartition(ctx context.Context, logger logr.Logger, sts *appsv1.StatefulSet, ordinal int32) (recon.Result, error) {
	if err := resourceapply.ReleaseVoter(ctx, m.client, sts, ordinal); err != nil {
		return recon.Result{}, fmt.Errorf("advance voter template partition: %w", err)
	}
	logger.Info("Advanced voter template rollout", "statefulset", sts.Name, "partition", ordinal)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

// An ordinary rollout releases the highest ordinal on an old revision.
// An OnDelete repair prefers an unavailable Pod on an old revision.
// Wait for Pods already released, including after a controller restart.
// With no target, return zero to clear the rolling partition.
func (m *Manager) nextVoterReplacement(ctx context.Context, template voterTemplate) (*corev1.Pod, int32, error) {
	sts := template.sts
	var target *corev1.Pod
	var next int32
	for ordinal := *sts.Spec.Replicas - 1; ordinal >= 0; ordinal-- {
		pod, err := resourceapply.ReadVoter(ctx, m.reader, sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil {
			return nil, 0, err
		}
		switch portworkload.AssessVoter(sts, pod, ordinal) {
		case portworkload.ConfirmVoter:
			continue
		case portworkload.WaitForVoter, portworkload.RepairReleasedVoter:
			return nil, 0, portworkload.ErrVoterRolloutWaiting
		case portworkload.ReplaceVoter:
		}
		if template.repair == "" || !portworkload.PodReady(pod) {
			return pod, ordinal, nil
		}
		if target == nil {
			target, next = pod, ordinal
		}
	}
	return target, next, nil
}

func skipVoterRollout(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Spec.Paused || cluster.DeletionTimestamp != nil ||
		(cluster.Status.BreakGlass != nil && cluster.Status.BreakGlass.Active && cluster.Spec.BreakGlassAck != cluster.Status.BreakGlass.Nonce) ||
		!cluster.Status.Initialized || cluster.Status.Upgrade != nil ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate
}

func (m *Manager) voterRolloutHeld(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.Pod, err error) (recon.Result, error) {
	if !errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{}, err
	}
	target := "voter pool"
	if pod != nil {
		target = pod.Name
	}
	logger.Info("Holding voter template rollout", "target", target, "reason", err.Error())
	if m.recorder != nil {
		m.recorder.Eventf(cluster, nil, corev1.EventTypeNormal, constants.ReasonVoterRolloutWaiting,
			"ReconcileVoterRollout", "Holding replacement of %s: %s", target, err.Error())
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
