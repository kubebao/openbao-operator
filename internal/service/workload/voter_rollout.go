package workload

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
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
	if err := m.guardPoolsOnWithdrawal(ctx, cluster, template, desired); err != nil {
		return err
	}
	return m.prepareRollingTemplate(ctx, cluster, template, desired, repairingOriginal)
}

func (m *Manager) prepareRollingTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, repairingOriginal bool,
) error {
	existing := template.sts
	fingerprint, err := portworkload.TemplateFingerprint(&desired.Spec.Template)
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
	if *existing.Spec.Replicas == 1 && !template.holdsUpgradeGrowth(cluster) && !template.expandingHeldVoter(cluster) {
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
		// A legacy or failed attempt might lack accepted inputs.
		// Never publish the next version through an open partition.
		if progress.TargetVersion != "" && progress.TargetVersion != portworkload.RollingInputsFor(cluster).Version {
			return true, portworkload.ErrVoterTemplateRolloutPending
		}
		return true, nil
	}
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas > 1 {
		direct := !pendingVersionUpgrade(cluster) && !portworkload.NeedsVoterImageCheck(cluster, desired) &&
			portworkload.VoterPartition(existing) == 0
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

// RollingTarget identifies the voter workload before a snapshot or
// publication. Resolve the same startup inputs again when publishing.
func (m *Manager) RollingTarget(ctx context.Context, logger logr.Logger, c *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, spec StatefulSetSpec, content string) (string, error) {
	key, err := m.resolveStaticUnsealSource(ctx, logger, c, existing, spec)
	if err != nil {
		return "", err
	}
	spec.staticUnsealSecret = key
	desired, err := m.renderPool(c, content, spec, existing)
	if err != nil {
		return "", err
	}
	return renderedTarget(existing, desired)
}

// Resolve defaults for the approval without changing the rollout marker.
// Older markers identify the original render before Kubernetes defaulting.
func renderedTarget(existing, desired *appsv1.StatefulSet) (string, error) {
	next := *desired
	desired.Spec.Template.Spec.DeepCopyInto(&next.Spec.Template.Spec)
	portworkload.SetImagePullPolicies(existing, &next.Spec.Template.Spec)
	return portworkload.RollingTarget(&next)
}

func (spec StatefulSetSpec) checkRollingTarget(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) error {
	if spec.RollingTarget == "" {
		return nil
	}
	observed, err := renderedTarget(existing, desired)
	if err != nil {
		return err
	}
	if observed != spec.RollingTarget || !approvedRollingTarget(cluster, existing, observed) {
		return fmt.Errorf("rolling preparation changed: %w", portworkload.ErrVoterRolloutWaiting)
	}
	return nil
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

// A replacement needs fresh evidence that all voters still use the original
// revision. Both paths must lock the partition before publishing the template.
func (m *Manager) freezeVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet,
	fingerprint string, refresh bool,
) (string, error) {
	if refresh {
		err := m.checkPoolPods(ctx, existing, func(_ int32, pod *corev1.Pod) bool {
			image, _ := observedPodImage(existing, pod, cluster.Status.CurrentVersion)
			return image != "" && portworkload.PodReady(pod) && pod.Labels[appsv1.StatefulSetRevisionLabel] == existing.Status.CurrentRevision
		})
		if err != nil {
			return "", err
		}
		var live openbaov1alpha1.OpenBaoCluster
		if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), &live); err != nil {
			return "", fmt.Errorf("confirm replacement of frozen voter template: %w", err)
		}
		if !portworkload.CurrentRollingRequest(cluster, &live) || live.Status.Upgrade != nil ||
			!ptr.Equal(cluster.Status.RollingPreparation(), live.Status.RollingPreparation()) {
			return "", portworkload.ErrVoterTemplateRolloutPending
		}
	}
	if portworkload.PrefixChangesImage(cluster, existing, desired) {
		// Only AdminOps may release this image after the snapshot.
		fingerprint = deferredVoterTemplate + fingerprint
	}
	return fingerprint, m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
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
	case freezeVoterPartition, refreshVoterPreparation:
		return m.freezeVoterPublication(ctx, cluster, existing, desired, fingerprint, action == refreshVoterPreparation)
	case restoreVoterMarkers:
		return "", m.restoreFrozenVoterPublication(ctx, cluster, template, desired, fingerprint)
	case withdrawVoterUpgrade:
		return fingerprint, nil
	case activateDeferredVoterTemplate:
		err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, template.fingerprint)
		return "", cmp.Or(err, portworkload.ErrVoterTemplateRolloutPending)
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
	_, observed := template.observedSourceGeneration(cluster)
	if !observed || template.repair != "" || !template.frozenAtCurrentRevision() ||
		(template.version != "" && template.version != cluster.Spec.Version) || image != template.image ||
		!ptr.Equal(desired.Spec.Replicas, existing.Spec.Replicas) ||
		portworkload.RollingVoters(cluster, existing) != *existing.Spec.Replicas {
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
	if template.heldPrefixImage(cluster) {
		fingerprint = deferredVoterTemplate + fingerprint
	}
	marked.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	marked.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	if err := resourceapply.PatchVoterRollout(ctx, m.client, existing, marked); err != nil {
		return fmt.Errorf("restore frozen voter publication markers: %w", err)
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

// A hold can precede a failed publication. Recheck even a no-op so a
// concurrent release cannot authorize publication against a stale partition.
func (m *Manager) updateVoterHold(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet,
	prepare func(*appsv1.StatefulSet) *appsv1.StatefulSet,
) error {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return fmt.Errorf("confirm voter workload before holding the template: %w", err)
	}
	if live.UID != existing.UID || live.ResourceVersion != existing.ResourceVersion || live.DeletionTimestamp != nil {
		return apierrors.NewConflict(appsv1.Resource("statefulsets"), live.Name, fmt.Errorf("StatefulSet changed before holding the voter template"))
	}
	if err := resourceownership.RequireOwnerProof("hold voter template", live, cluster); err != nil {
		return err
	}
	held := prepare(live)
	delete(held.Annotations, constants.AnnotationVoterRolloutObservation)
	if apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, held.Spec.UpdateStrategy) && apiequality.Semantic.DeepEqual(live.Annotations, held.Annotations) {
		return nil
	}
	if err := resourceapply.PatchVoterRollout(ctx, m.client, live, held); err != nil {
		return fmt.Errorf("hold voter template before publication: %w", err)
	}
	*existing = *held.DeepCopy()
	return nil
}

func (m *Manager) lockVoterPartition(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, partition int32,
) error {
	return m.updateVoterHold(ctx, cluster, existing, func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		locked := portworkload.WithPartition(live, partition)
		// Converting a settled OnDelete set acquires a new lock. A divergent
		// OnDelete set already protects a retained BlueGreen revision.
		settled := live.Status.CurrentRevision != "" && live.Status.CurrentRevision == live.Status.UpdateRevision
		if portworkload.NeedsVoterImageCheck(cluster, desired) && portworkload.VoterPartition(live) == 0 &&
			(live.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType || settled) {
			metav1.SetMetaDataAnnotation(&locked.ObjectMeta, constants.AnnotationVoterPrefixHold, string(live.UID))
		}
		prepareLockedVoterAnnotations(locked, desired)
		return locked
	})
}

// The read pool can finish restarting or start draining while the upgrade is
// frozen. Keep the published voter restart and fingerprint all other changes.
func (spec StatefulSetSpec) preserveFrozenRestart(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) {
	if spec.RestartAt == nil || spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate || existing.Spec.Replicas == nil || (*existing.Spec.Replicas <= 1 && cluster.Spec.Replicas <= 1) {
		return
	}
	v := readVoterTemplate(existing)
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
	// A completed retry can restore RollingUpdate before the controller
	// acknowledges the request. Preserve the selected count through both.
	p := cluster.Status.Upgrade
	if ptr.Equal(desired.Spec.Replicas, v.sts.Spec.Replicas) &&
		(p != nil && p.Failure != nil && v.repair == "" || v.publishedUpgrade(cluster) || v.needsFrozenRefresh(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec))) {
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
}

// Persist the deferred receipt with the full partition. A failed ConfigMap or
// template publication can then resume without releasing the promoted Pods.
func (m *Manager) deferPromotedVoterTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, marker string,
) error {
	return m.updateVoterHold(ctx, cluster, existing, func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		keepReversedVoterImage(cluster, live, desired)
		locked := portworkload.WithPartition(live, frozenVoterPartition(cluster, live))
		metav1.SetMetaDataAnnotation(&locked.ObjectMeta, constants.AnnotationVoterRolloutTemplate, marker)
		// Keep the generation that acquired the lock until the template commits.
		locked.Annotations[constants.AnnotationVoterHandoffGeneration] = strconv.FormatInt(cluster.Generation, 10)
		prepareLockedVoterAnnotations(locked, desired)
		return locked
	})
}

// Stage a corrected template without raising an in-flight partition or allowing
// Kubernetes to advance on readiness alone. Guarded repairs own replacements
// until every voter has the requested template and fresh Raft health.
func (m *Manager) holdVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, annotation, value string) error {
	return m.updateVoterHold(ctx, cluster, existing, func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		held := live.DeepCopy()
		held.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		metav1.SetMetaDataAnnotation(&held.ObjectMeta, annotation, value)
		delete(held.Annotations, constants.AnnotationVoterPrefixHold)
		switch annotation {
		case constants.AnnotationVoterRetryHold:
			portworkload.RecordVoterRetryPartition(cluster, live, held)
		case constants.AnnotationVoterTemplateRepair:
			// Activate the deferred template under OnDelete while a new version
			// or replica count waits.
			if held.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+value {
				held.Annotations[constants.AnnotationVoterRolloutTemplate] = value
			}
			delete(held.Annotations, constants.AnnotationVoterPreviousImage)
		}
		return held
	})
}

// VoterRolloutOwnsReplacements reports whether a separate restart must yield.
// Even an incomplete publication can block a restart while revisions differ.
func VoterRolloutOwnsReplacements(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	template := readVoterTemplate(sts)
	if template.hasReplacementHold() {
		return true
	}
	return sts.Status.CurrentRevision != sts.Status.UpdateRevision &&
		!template.blueGreenOnDelete(cluster) && !template.retainsCurrentRevision(cluster)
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
	// A full partition can be the only write that committed before a
	// publication conflict. There is no older rollout left to finish.
	if !v.hasDistinctRevisions() && !v.hasReplacementHold() && !v.currentGeneration(cluster) {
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
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0 {
		return recon.Result{}, nil
	}
	if !observedVoterRevision(sts) || template.awaitingRepairTemplate() {
		return wait, nil
	}
	if template.repair == "" && portworkload.VoterPartition(sts) == 0 {
		return recon.Result{}, nil
	}

	// A previously published configuration can still finish while a
	// prefix edit waits for publication. Check images once it is current.
	if portworkload.NeedsVoterImageCheck(cluster, sts) && template.currentGeneration(cluster) {
		state, err := m.comparePrefixRollout(ctx, cluster, sts)
		if err != nil || state != portworkload.PrefixUnchanged {
			return wait, err
		}
	}

	return m.activatePublishedVoter(ctx, logger, cluster, template)
}

func (m *Manager) comparePrefixRollout(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.PrefixRollout, error) {
	return portworkload.ComparePrefixRollout(cluster, sts, func(name string) (*corev1.Pod, error) {
		return m.poolPod(ctx, sts.Namespace, name)
	})
}

func (m *Manager) activatePublishedVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
) (recon.Result, error) {
	sts := template.sts
	step, err := (portworkload.VoterActivation{}).Next(sts, func(name string) (*corev1.Pod, error) {
		return resourceapply.ReadVoter(ctx, m.reader, sts, name)
	})
	if apierrors.IsNotFound(err) || errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if err != nil {
		return recon.Result{}, err
	}
	if step.Action == portworkload.WaitForVoter {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if step.Action == portworkload.VerifyVoters && template.repair != "" {
		return m.finishVoterTemplateRepair(ctx, logger, cluster, sts)
	}
	target := step.Pod
	if err := m.checkActivation(ctx, logger, cluster, sts, target); err != nil {
		return m.voterRolloutHeld(logger, cluster, target, err)
	}
	if step.Action == portworkload.RepairVoter && template.repair != "" {
		if err := resourceapply.DeleteVoter(ctx, m.reader, m.client, sts, target); err != nil {
			return m.voterRolloutHeld(logger, cluster, target, err)
		}
		logger.Info("Replacing voter for corrected template", "pod", target.Name, "uid", target.UID)
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.advanceVoterPartition(ctx, logger, sts, step.Ordinal)
}

// Check health using the published voter count. Recheck authority using
// the original request, which can include a pending capacity change.
func (m *Manager) checkActivation(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) error {
	action := voterDisruption{}
	if target != nil {
		action = voterDisruption{target: target.Name, targetUID: string(target.UID), replacing: true}
	}
	if err := m.checkVoterDisruption(ctx, logger, cluster, sts, action); err != nil {
		return err
	}
	if sts.Spec.Template.Annotations[configHashAnnotation] != "" {
		if err := m.CheckVoterConfig(ctx, cluster, sts); err != nil {
			return err
		}
	}
	return m.checkTopology(ctx, cluster)
}

func (m *Manager) advanceVoterPartition(ctx context.Context, logger logr.Logger, sts *appsv1.StatefulSet, ordinal int32) (recon.Result, error) {
	if err := resourceapply.ReleaseVoter(ctx, m.client, sts, ordinal); err != nil {
		return recon.Result{}, fmt.Errorf("advance voter template partition: %w", err)
	}
	logger.Info("Advanced voter template rollout", "statefulset", sts.Name, "partition", ordinal)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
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
