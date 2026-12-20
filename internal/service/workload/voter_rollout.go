package workload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const deferredVoterTemplate = portworkload.DeferredVoterTemplatePrefix

// prepareVoterTemplateRollout freezes the live partition before publishing a
// changed template. The template digest uses the rendered input, avoiding API
// defaults and detecting field removals as well as additions.
func (m *Manager) prepareVoterTemplateRollout(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, existing, desired *appsv1.StatefulSet) error {
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate ||
		existing.Spec.Replicas == nil || *existing.Spec.Replicas < 1 {
		return nil
	}
	if err := prepareLegacyVoterDigest(cluster, existing, desired); err != nil {
		return err
	}
	repairingOriginal, err := preparePrefixCorrection(cluster, existing, desired)
	if err != nil {
		return err
	}
	heldScaleUp := scaleUpWithHeldVoter(cluster, existing)
	data, err := json.Marshal(desired.Spec.Template)
	if err != nil {
		return err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(data))
	if *existing.Spec.Replicas == 1 {
		// Keep publishing replica and generation changes during an upgrade.
		if cluster.Status.Upgrade != nil {
			return nil
		}
		if desiredStatefulSetReplicas(cluster, true, spec) == 1 {
			if portworkload.PrefixChangesImage(cluster, existing, desired) {
				return m.lockVoterTemplate(ctx, cluster, existing, desired)
			}
			if !isIdlePromotedVoterTemplate(cluster, existing, desired) {
				prepareSingleVoterChange(cluster, existing, desired, fingerprint)
				// Retry an interrupted promotion through the normal publication
				// path, including the partition and configuration checks.
				if existing.Annotations[constants.AnnotationVoterRolloutTemplate] != deferredVoterTemplate+fingerprint {
					return nil
				}
			}
		} else if !portworkload.NeedsVoterImageCheck(cluster, desired) &&
			(cluster.Status.CurrentVersion != cluster.Spec.Version || (!heldScaleUp && voterPartition(existing) == 0)) {
			return nil
		}
	}
	if repairingOriginal {
		marker := existing.Annotations[constants.AnnotationVoterRolloutTemplate]
		if existing.Annotations[constants.AnnotationVoterTemplateRepair] == marker &&
			(marker == fingerprint || apiequality.Semantic.DeepEqual(existing.Spec.Template, desired.Spec.Template)) {
			return portworkload.ErrVoterTemplateRolloutPending
		}
	}
	if heldScaleUp {
		_, requested, err := m.heldVoterImages(ctx, existing, desired)
		if err != nil {
			return err
		}
		return m.prepareHeldVoterTemplate(ctx, cluster, existing, desired, fingerprint, requested)
	}
	return m.prepareVoterPublication(ctx, cluster, existing, desired, fingerprint)
}

// A legacy digest does not identify its original tag. Save the original
// image with the partition and template so AdminOps can check the Pods
// even when the version strings match. This does not transfer ownership
// of a partition retained from BlueGreen.
func prepareLegacyVoterDigest(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) error {
	delete(desired.Annotations, constants.AnnotationVoterDigestSource)
	current := cluster.Status.CurrentVersion
	if cluster.Status.Upgrade != nil {
		return nil
	}
	previous := existing.Annotations[constants.AnnotationVoterDigestSource]
	if previous == "" {
		// An older controller could lock the default image before saving
		// its source. Only a hold for this StatefulSet can recover that
		// handoff after the user pins the target.
		locked := portworkload.HasVoterPrefixHold(existing) && voterPartition(existing) >= *existing.Spec.Replicas
		if (cluster.Spec.Image != "" && !locked) || existing.Annotations[constants.AnnotationVoterTemplateVersion] != "" ||
			(current != "" && current != cluster.Spec.Version) {
			return nil
		}
		previous = existing.Annotations[constants.AnnotationResolvedMainImage]
		if previous != portworkload.OpenBaoContainerImage(&existing.Spec.Template.Spec) {
			return nil
		}
	} else if voterPartition(existing) < *existing.Spec.Replicas {
		return nil
	}
	if !strings.Contains(previous, "@sha256:") || previous == portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec) {
		return nil
	}
	if current == "" || existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	desired.Annotations[constants.AnnotationVoterDigestSource] = previous
	return nil
}

// A later request at the same version supersedes a configuration hold. Publish the
// ordinary fingerprint with the new template, keeping partition one until
// Kubernetes observes that write. A retry of the switch itself stays held.
func prepareSingleVoterChange(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) {
	if cluster.Spec.Replicas != 1 || cluster.Spec.Version != cluster.Status.CurrentVersion ||
		desired.Annotations[constants.AnnotationVoterDigestSource] != "" {
		return
	}
	current := existing.Annotations[constants.AnnotationResolvedMainImage]
	next := desired.Annotations[constants.AnnotationResolvedMainImage]
	if next == "" {
		return
	}
	if portworkload.DeferredVoterPromotion(cluster, existing) {
		// Resolving a tag again cannot activate a promotion. Reader ordering
		// can delay an actual restart until a second write in this generation.
		restart := desired.Spec.Template.Annotations[constants.AnnotationRestartAt]
		sameRequest := existing.Annotations[constants.AnnotationClusterGeneration] == strconv.FormatInt(cluster.Generation, 10)
		if sameRequest && (current != next || restart == "" || restart == existing.Spec.Template.Annotations[constants.AnnotationRestartAt]) {
			fingerprint = deferredVoterTemplate + fingerprint
		}
	} else if !portworkload.SingleVoterRolloutHeld(cluster, existing) {
		return
	}

	// Either the hold or an active rollout can span several resolutions.
	// Keep the original reference until the voter can actually be replaced.
	previous := existing.Annotations[constants.AnnotationVoterPreviousImage]
	if previous == "" {
		previous = current
	}
	if previous != next {
		desired.Annotations[constants.AnnotationVoterPreviousImage] = previous
	}
	// Include the latest fingerprint on every apply under this hold.
	// Omitting it deletes the receipt when a second edit arrives.
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
}

func (m *Manager) prepareVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
	existing, desired *appsv1.StatefulSet, fingerprint string,
) error {
	if accepted, err := m.prepareMatchingVoterTemplate(ctx, cluster, existing, desired, fingerprint); err != nil || accepted {
		return err
	}
	previous := existing.Annotations[constants.AnnotationVoterRolloutTemplate]
	if cluster.Status.Upgrade != nil && cluster.Status.Upgrade.Failure != nil {
		// A configuration edit can arrive with a retry. Preserve a full
		// prefix partition until AdminOps checks the snapshot and starts
		// the reset. OnDelete would let a recreated Pod use the new image.
		if !portworkload.SameServerVersion(cluster) || voterPartition(existing) < *existing.Spec.Replicas {
			if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterRetryHold, "true"); err != nil {
				return err
			}
		}
		desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
		return nil
	}
	// An idle BlueGreen -> RollingUpdate switch must retain the promoted Pods
	// when their OnDelete template already differed before the switch.
	if isIdlePromotedVoterTemplate(cluster, existing, desired) {
		if err := m.deferPromotedVoterTemplate(ctx, cluster, existing, desired, fingerprint); err != nil {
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
	if voterTemplateNeedsCorrection(cluster, existing) {
		return m.prepareVoterTemplateCorrection(ctx, cluster, existing, desired, fingerprint)
	}
	if portworkload.PrefixChangesImage(cluster, existing, desired) {
		// The snapshot can still be pending when a later edit changes the
		// generation. Only AdminOps can release the new image.
		fingerprint = deferredVoterTemplate + fingerprint
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	return m.lockVoterTemplate(ctx, cluster, existing, desired)
}

func scaleUpWithHeldVoter(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	// The strategy can be accepted before Workload converts OnDelete. A failed
	// publication can also leave the full partition above the sole voter.
	return *sts.Spec.Replicas == 1 && cluster.Spec.Replicas > 1 &&
		(sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType || voterPartition(sts) > 0) &&
		(portworkload.RetainedBlueVoter(cluster, sts) || portworkload.VersionPrefixDiffers(cluster) || portworkload.HasVoterPrefixHold(sts)) &&
		sts.Annotations[constants.AnnotationVoterTemplateRepair] == "" && sts.Annotations[constants.AnnotationVoterRetryHold] == ""
}

// Compare the request with the voters under the partition. The published
// template can already contain the new image, even after a controller restart.
func (m *Manager) heldVoterImages(ctx context.Context, existing, desired *appsv1.StatefulSet) (published, requested portworkload.PrefixRollout, err error) {
	for ordinal := int32(0); ordinal < *existing.Spec.Replicas; ordinal++ {
		pod, err := m.voterPod(ctx, existing, ordinal)
		if err != nil {
			return 0, 0, err
		}
		state := portworkload.CompareVoterImage(existing, pod)
		request := portworkload.CompareRetainedVoterImage(existing, desired, pod)
		if request == portworkload.PrefixWaiting || (ordinal > 0 && (state != published || request != requested)) {
			return 0, 0, portworkload.ErrVoterTemplateRolloutPending
		}
		published, requested = state, request
	}
	return published, requested, nil
}

func (m *Manager) prepareHeldVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string, requested portworkload.PrefixRollout) error {
	retained := portworkload.RetainedBlueVoter(cluster, existing)
	// A second edit can arrive after a digest change was published under a
	// full partition. Keep it deferred until AdminOps takes over.
	sameVersion := cluster.Status.CurrentVersion == cluster.Spec.Version && !portworkload.NeedsVoterImageCheck(cluster, desired)
	keepOriginal := retained && *existing.Spec.Replicas == 1 &&
		(requested == portworkload.PrefixUnchanged || (sameVersion && voterPartition(existing) <= 1))
	if requested == portworkload.PrefixUpgrade && sameVersion && !keepOriginal {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	if retained || requested == portworkload.PrefixUpgrade {
		fingerprint = deferredVoterTemplate + fingerprint
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	if keepOriginal {
		// Only ordinal zero stays on the promoted revision. Install the
		// partition before publishing the larger count, even after a retry.
		return m.lockVoterPartition(ctx, cluster, existing, desired, 1)
	}
	return m.lockVoterTemplate(ctx, cluster, existing, desired)
}

func voterTemplateNeedsCorrection(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		return true
	}
	if sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" || sts.Status.CurrentRevision == sts.Status.UpdateRevision {
		return false
	}
	// A tag can reach the template before a scale-up. Extending an existing
	// partition above ordinal zero cannot change which revision starts that
	// voter. A retained BlueGreen revision still belongs to the handoff.
	return *sts.Spec.Replicas != 1 || voterPartition(sts) == 0 || portworkload.RetainedBlueVoter(cluster, sts)
}

func (m *Manager) lockVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) error {
	return m.lockVoterPartition(ctx, cluster, existing, desired, fullVoterPartition(cluster, existing))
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
	locked := live.DeepCopy()
	locked.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	if locked.Spec.UpdateStrategy.RollingUpdate == nil {
		locked.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
	}
	locked.Spec.UpdateStrategy.RollingUpdate.Partition = &partition
	// Converting a settled OnDelete set acquires a new lock. A divergent
	// OnDelete set already protects a retained BlueGreen revision.
	settled := live.Status.CurrentRevision != "" && live.Status.CurrentRevision == live.Status.UpdateRevision
	if portworkload.NeedsVoterImageCheck(cluster, desired) && voterPartition(live) == 0 &&
		(live.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType || settled) {
		metav1.SetMetaDataAnnotation(&locked.ObjectMeta, constants.AnnotationVoterPrefixHold, string(live.UID))
	}
	prepareLockedVoterAnnotations(locked, desired)
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, locked.Spec.UpdateStrategy) ||
		!apiequality.Semantic.DeepEqual(live.Annotations, locked.Annotations) {
		if err := m.client.Patch(ctx, locked, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
			return fmt.Errorf("lock voter partition before changing template: %w", err)
		}
		*existing = *locked.DeepCopy()
	}
	return nil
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
	if !voterTemplateScaleAllowed(existing, cluster.Spec.Replicas) {
		return false, nil
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = existing.Annotations[constants.AnnotationVoterRolloutTemplate]
	return true, nil
}

// A matching template does not release a replica change during an active
// rollout or repair. A settled workload can scale without locking a new template.
func voterTemplateScaleAllowed(existing *appsv1.StatefulSet, replicas int32) bool {
	return *existing.Spec.Replicas == replicas ||
		(existing.Annotations[constants.AnnotationVoterTemplateRepair] == "" && existing.Status.CurrentRevision == existing.Status.UpdateRevision)
}

func isIdlePromotedVoterTemplate(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) bool {
	if cluster.Status.Upgrade != nil || existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" ||
		strings.HasPrefix(existing.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate) ||
		existing.Annotations[constants.AnnotationVoterRetryHold] != "" || existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false
	}
	promoted := cluster.Status.BlueGreen
	settledPromotion := promoted != nil && promoted.Phase == openbaov1alpha1.PhaseIdle && promoted.BlueRevision != "" &&
		existing.Name == cluster.Name+"-"+promoted.BlueRevision && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		*existing.Spec.Replicas == cluster.Spec.Replicas && existing.Status.ObservedGeneration >= existing.Generation &&
		existing.Status.Replicas == *existing.Spec.Replicas && existing.Status.CurrentReplicas == *existing.Spec.Replicas &&
		existing.Status.ReadyReplicas == *existing.Spec.Replicas
	if existing.Status.CurrentRevision != existing.Status.UpdateRevision {
		return settledPromotion || apiequality.Semantic.DeepDerivative(desired.Spec.Template, existing.Spec.Template)
	}

	// Workload can render the request on OnDelete before AdminOps accepts it.
	// In that case even one further generation is a separate request.
	source := existing.Annotations[constants.AnnotationClusterGeneration]
	if pending := existing.Annotations[constants.AnnotationVoterHandoffGeneration]; pending != "" {
		if pending != source || pending != strconv.FormatInt(cluster.Generation, 10) {
			return false
		}
	} else if source != strconv.FormatInt(cluster.Generation-1, 10) {
		return false
	}

	// The rolling configuration can create the first distinct revision.
	// Defer it before publishing the template, even if all promoted voters
	// still match the OnDelete template. Leave image changes and requested
	// restarts to their own rollout paths.
	current, next := &existing.Spec.Template, &desired.Spec.Template
	return settledPromotion && existing.Status.CurrentRevision != "" &&
		current.Annotations[configHashAnnotation] != next.Annotations[configHashAnnotation] &&
		current.Annotations[constants.AnnotationRestartAt] == next.Annotations[constants.AnnotationRestartAt] &&
		portworkload.OpenBaoContainerImage(&current.Spec) == portworkload.OpenBaoContainerImage(&next.Spec) &&
		onlyPromotionConfigChanged(existing, desired)
}

// Ignore API defaults, but never defer a separate request such as a resource change.
func onlyPromotionConfigChanged(existing, desired *appsv1.StatefulSet) bool {
	// DeepDerivative tolerates missing fields, including removed requests.
	// Compare resource requirements in both directions before defaulting.
	sameResources := func(a, b corev1.Container) bool {
		return a.Name == b.Name && apiequality.Semantic.DeepEqual(a.Resources, b.Resources)
	}
	from, to := &existing.Spec.Template.Spec, &desired.Spec.Template.Spec
	if !slices.EqualFunc(from.Containers, to.Containers, sameResources) ||
		!slices.EqualFunc(from.InitContainers, to.InitContainers, sameResources) {
		return false
	}
	expected := existing.DeepCopy()
	metav1.SetMetaDataAnnotation(&expected.Spec.Template.ObjectMeta, configHashAnnotation, desired.Spec.Template.Annotations[configHashAnnotation])
	if !samePromotionMetadata(expected, desired) {
		return false
	}
	// Compare the fields we send to the API. For example, an omitted
	// probe success threshold is zero in Go and defaults to one on read.
	next, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&desired.Spec.Template)
	if err != nil {
		return false
	}
	current, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&expected.Spec.Template)
	return err == nil && apiequality.Semantic.DeepDerivative(next, current)
}

// Server-side apply retains an omitted label or annotation if another
// manager owns the key. An omission without that evidence is a removal.
func samePromotionMetadata(existing, desired *appsv1.StatefulSet) bool {
	from, to := &existing.Spec.Template, &desired.Spec.Template
	if maps.Equal(from.Labels, to.Labels) && maps.Equal(from.Annotations, to.Annotations) {
		return true
	}

	others := fieldpath.NewSet()
	for _, entry := range existing.ManagedFields {
		if entry.Manager == constants.FieldOwnerOpenBaoOperator || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		fields := fieldpath.NewSet()
		if err := fields.FromJSON(entry.FieldsV1.GetRawReader()); err == nil {
			others = others.Union(fields)
		}
	}
	same := func(field string, current, next map[string]string) bool {
		for key, value := range next {
			if old, ok := current[key]; !ok || old != value {
				return false
			}
		}
		for key := range current {
			if _, ok := next[key]; !ok && !others.Has(fieldpath.MakePathOrDie("spec", "template", "metadata", field, key)) {
				return false
			}
		}
		return true
	}
	return same("labels", from.Labels, to.Labels) && same("annotations", from.Annotations, to.Annotations)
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
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string,
) error {
	if err := resourceownership.RequireOwnerProof("defer promoted voter template", existing, cluster); err != nil {
		return err
	}
	locked := existing.DeepCopy()
	partition := fullVoterPartition(cluster, existing)
	locked.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	if locked.Annotations == nil {
		locked.Annotations = map[string]string{}
	}
	locked.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	prepareLockedVoterAnnotations(locked, desired)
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
	if annotation == constants.AnnotationVoterRetryHold {
		portworkload.RecordVoterRetryPartition(cluster, live, held)
	}
	delete(held.Annotations, constants.AnnotationVoterPrefixHold)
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
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 1 {
		return m.reconcileSingleVoterPartition(ctx, logger, cluster, sts)
	}
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || (strings.HasPrefix(marker, deferredVoterTemplate) && sts.Annotations[constants.AnnotationVoterTemplateRepair] == "") {
		return recon.Result{}, nil
	}
	if wait, err := m.waitForVersionUpgrade(ctx, cluster, sts); err != nil || wait {
		return recon.Result{}, err
	}
	if err := resourceownership.RequireOwnerProof("advance voter template rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	if sts.Spec.Replicas == nil || sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if *sts.Spec.Replicas < 1 {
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
	partition := voterPartition(sts)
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
	return m.advanceVoterPartition(ctx, logger, sts, partition)
}

func voterPartition(sts *appsv1.StatefulSet) int32 {
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil && rolling.Partition != nil {
		return *rolling.Partition
	}
	return 0
}

// An interrupted scale-up or image change can leave the only voter locked
// before publication. After withdrawal, wait for the requested generation
// and matching images. A pending prefix edit still belongs to AdminOps.
func (m *Manager) reconcileSingleVoterPartition(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	if voterPartition(sts) <= 0 ||
		cluster.Spec.Replicas != 1 || cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion != cluster.Spec.Version ||
		cluster.Status.OperationLock != nil || sts.DeletionTimestamp != nil ||
		sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" || sts.Annotations[constants.AnnotationVoterRetryHold] != "" ||
		sts.Annotations[constants.AnnotationClusterGeneration] != strconv.FormatInt(cluster.Generation, 10) {
		return recon.Result{}, nil
	}
	if err := resourceownership.RequireOwnerProof("resume single voter rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return wait, nil
	}
	// Matching images alone cannot release the handoff partition. A later
	// ordinary rollout also needs an observed publication and the live Pod.
	retained := portworkload.RetainedBlueVoter(cluster, sts)
	if retained && !portworkload.ActiveSingleVoterRollout(cluster, sts) {
		return recon.Result{}, nil
	}
	pod, err := m.voterPod(ctx, sts, 0)
	if err != nil {
		return wait, err
	}
	switch portworkload.CompareVoterImage(sts, pod) {
	case portworkload.PrefixUnchanged:
		// The voter already runs the requested image.
	case portworkload.PrefixUpgrade:
		// Only the prior image recorded with this ordinary template is
		// eligible. Prefix changes and unconfirmed images stay held.
		if !retained || sts.Annotations[constants.AnnotationVoterPreviousImage] != portworkload.OpenBaoContainerImage(&pod.Spec) {
			return wait, nil
		}
	default:
		return wait, nil
	}
	if retained && (pod.UID == "" || !isPodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.CurrentRevision ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))) {
		return wait, nil
	}
	return m.advanceVoterPartition(ctx, logger, sts, 0)
}

func (m *Manager) voterPod(ctx context.Context, sts *appsv1.StatefulSet, ordinal int32) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

func (m *Manager) advanceVoterPartition(ctx context.Context, logger logr.Logger, sts *appsv1.StatefulSet, partition int32) (recon.Result, error) {
	updated := sts.DeepCopy()
	if partition == 0 {
		delete(updated.Annotations, constants.AnnotationVoterPrefixHold)
		delete(updated.Annotations, constants.AnnotationVoterPreviousImage)
	}
	updated.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	if err := m.client.Patch(ctx, updated, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return recon.Result{}, fmt.Errorf("advance voter template partition: %w", err)
	}
	logger.Info("Advanced voter template rollout", "statefulset", sts.Name, "partition", partition)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

// Finish a previously published configuration before a deferred version
// change. AdminOps owns an image change once its generation is published.
func (m *Manager) waitForVersionUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (bool, error) {
	if cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion == cluster.Spec.Version ||
		sts.Annotations[constants.AnnotationClusterGeneration] != strconv.FormatInt(cluster.Generation, 10) {
		return false, nil
	}
	if !portworkload.VersionPrefixDiffers(cluster) {
		return true, nil
	}
	state, err := portworkload.ComparePrefixRollout(cluster, sts, func(name string) (*corev1.Pod, error) {
		pod := &corev1.Pod{}
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return pod, nil
	})
	return state != portworkload.PrefixUnchanged, err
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

// A voter can need several corrections before it becomes Ready. During
// OnDelete repair, keep the accepted image and version spelling until
// status can identify the pending prefix change on the settled voters.
func preparePrefixCorrection(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) (bool, error) {
	if !portworkload.PrefixCorrectionPending(cluster, existing) {
		return false, nil
	}
	image := existing.Annotations[constants.AnnotationResolvedMainImage]
	if image == portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec) {
		return false, nil
	}
	if existing.Annotations[constants.AnnotationVoterTemplateRepair] == "" ||
		existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType ||
		existing.Spec.Replicas == nil || *existing.Spec.Replicas <= 1 {
		return false, portworkload.ErrVoterTemplateRolloutPending
	}
	// Verification covered the requested image. Neither the old digest nor
	// its admission label proves that the current signing policy accepts it.
	policy := cluster.Spec.ImageVerification
	if cluster.Spec.Profile == openbaov1alpha1.ProfileHardened ||
		(policy != nil && policy.Enabled && policy.FailurePolicy != "Warn") {
		return false, fmt.Errorf("%w: request the original voter image to finish the repair under the current verification policy", portworkload.ErrVoterTemplateRolloutPending)
	}
	bao := workloadContainer(desired.Spec.Template.Spec.Containers, constants.ContainerBao)
	if bao == nil {
		return false, portworkload.ErrVoterTemplateRolloutPending
	}
	bao.Image = image
	desired.Annotations[constants.AnnotationResolvedMainImage] = image
	desired.Annotations[constants.AnnotationVoterTemplateVersion] = existing.Annotations[constants.AnnotationVoterTemplateVersion]
	return true, nil
}

func workloadContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}
