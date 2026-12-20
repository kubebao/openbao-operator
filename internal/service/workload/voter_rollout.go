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
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate {
		return nil
	}
	if existing.Spec.Replicas == nil || *existing.Spec.Replicas < 1 {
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
	data, err := json.Marshal(desired.Spec.Template)
	if err != nil {
		return err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(data))
	if *existing.Spec.Replicas == 1 {
		if cluster.Status.Upgrade != nil {
			return nil
		}
		if desired.Spec.Replicas == nil || *desired.Spec.Replicas <= 1 {
			if portworkload.PrefixChangesImage(cluster, existing, desired) {
				return m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
			}
			if !template.isIdlePromotion(cluster, desired) {
				prepareSingleVoterChange(cluster, existing, desired, fingerprint)
				// Retry an interrupted promotion through the normal publication
				// path, including the partition and configuration checks.
				if template.marker != deferredVoterTemplate+fingerprint {
					return nil
				}
			}
		} else if !pendingVersionUpgrade(cluster) && !portworkload.NeedsVoterImageCheck(cluster, desired) &&
			!template.expandingHeldVoter(cluster) && voterPartition(existing) == 0 {
			return nil
		}
	}
	if repairingOriginal && template.repair == template.marker &&
		(template.marker == fingerprint || apiequality.Semantic.DeepEqual(existing.Spec.Template, desired.Spec.Template)) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	return m.prepareVoterPublication(ctx, cluster, template, desired, fingerprint)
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
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string,
) error {
	existing := template.sts
	if template.expandingHeldVoter(cluster) {
		_, requested, err := m.heldVoterImages(ctx, existing, desired)
		if err != nil {
			return err
		}
		return m.prepareHeldVoterTemplate(ctx, cluster, existing, desired, fingerprint, requested)
	}
	action := template.planPublication(cluster, desired, fingerprint)
	if action == rebindVoterRepair {
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, fingerprint); err != nil {
			return err
		}
		// The patch can activate a deferred marker. Use the returned object
		// for both the scale decision and any subsequent write.
		template = readVoterTemplate(existing)
		action = template.planMatchingTemplate(cluster, desired, fingerprint)
	}

	if template.needsHeldImageCheck(action) {
		published, requested, err := m.heldVoterImages(ctx, existing, desired)
		if err != nil {
			return err
		}
		if published == portworkload.PrefixUpgrade || desired.Annotations[constants.AnnotationVoterDigestSource] != "" {
			return m.prepareHeldVoterTemplate(ctx, cluster, existing, desired, fingerprint, requested)
		}
	}

	marker := fingerprint
	var err error
	switch action {
	case waitForVoterRollout:
		return portworkload.ErrVoterTemplateRolloutPending
	case keepVoterTemplate:
		marker = template.marker
		err = m.keepBoundVoterDigest(ctx, cluster, template, desired)
	case holdVoterRetry:
		// A prefix change or a new digest can select a different image of
		// the same server version. Preserve the full partition until AdminOps
		// checks the snapshot. OnDelete would let a recreated Pod use the new image.
		if !portworkload.SameServerVersion(cluster) || voterPartition(existing) < *existing.Spec.Replicas {
			err = m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterRetryHold, voterRetryHoldValue)
		}
	case deferVoterPromotion:
		marker = deferredVoterTemplate + fingerprint
		err = m.deferPromotedVoterTemplate(ctx, cluster, existing, desired, marker)
	case freezeVoterPartition:
		if portworkload.PrefixChangesImage(cluster, existing, desired) {
			// A later edit can change the generation before the snapshot completes.
			// Only AdminOps may release the published image.
			marker = deferredVoterTemplate + fingerprint
		}
		err = m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
	case restoreVoterMarkers:
		return m.restoreFrozenVoterPublication(ctx, cluster, template, desired, fingerprint)
	case withdrawVoterUpgrade:
		// The full partition already protects the running version.
	case activateDeferredVoterTemplate:
		if err := m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, template.fingerprint); err != nil {
			return err
		}
		return portworkload.ErrVoterTemplateRolloutPending
	case repairVoterTemplate:
		if err := m.requireVoterTemplateRepair(ctx, template); err != nil {
			return err
		}
		err = m.holdVoterTemplate(ctx, cluster, existing, constants.AnnotationVoterTemplateRepair, fingerprint)
	default:
		return fmt.Errorf("unknown voter publication action %d", action)
	}
	if err != nil {
		return err
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = marker
	return nil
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

func (v voterTemplate) scaleAllowed(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet, fingerprint string) bool {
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
	// Only the next prepared decrement can use the published version template.
	return cluster.Spec.Replicas < current && desired.Spec.Replicas != nil && *desired.Spec.Replicas == current-1 &&
		v.fingerprint == fingerprint && v.publishedUpgrade(cluster) && v.frozenAtCurrentRevision()
}

func (v voterTemplate) isIdlePromotion(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet) bool {
	existing := v.sts
	if cluster.Status.Upgrade != nil || v.repair != "" || v.deferred || v.retry != "" ||
		existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false
	}
	promoted := cluster.Status.BlueGreen
	settledPromotion := promoted != nil && promoted.Phase == openbaov1alpha1.PhaseIdle && promoted.BlueRevision != "" &&
		existing.Name == cluster.Name+"-"+promoted.BlueRevision && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		*existing.Spec.Replicas == cluster.Spec.Replicas && existing.Status.ObservedGeneration >= existing.Generation &&
		existing.Status.Replicas == *existing.Spec.Replicas && allReplicasCurrentAndReady(existing)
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
	// Reproduce the ConfigMap key and init input that bindVoterConfig
	// derives from the new hash. The running template can already be bound.
	if volume, ok := statefulSetVolume(existing, configVolumeName); ok && volume.ConfigMap != nil {
		for i := range expected.Spec.Template.Spec.InitContainers {
			c := &expected.Spec.Template.Spec.InitContainers[i]
			if c.Name == configInitContainerName {
				c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == constants.EnvConfigSourceHash })
			}
		}
		bindVoterConfig(existing, expected, volume.ConfigMap.Name)
	}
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
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, marker string,
) error {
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
	locked.Annotations[constants.AnnotationVoterRolloutTemplate] = marker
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
	if annotation == constants.AnnotationVoterTemplateRepair && held.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+value {
		// Activate the published template while a requested version or replica
		// count waits. OnDelete avoids recreating promoted Pods at currentRevision.
		held.Annotations[constants.AnnotationVoterRolloutTemplate] = value
	}
	delete(held.Annotations, constants.AnnotationVoterRolloutObservation)
	delete(held.Annotations, constants.AnnotationVoterPrefixHold)
	if !apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, held.Spec.UpdateStrategy) || !apiequality.Semantic.DeepEqual(live.Annotations, held.Annotations) {
		if err := m.client.Patch(ctx, held, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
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

	target, ordinal, err := m.nextVoterReplacement(ctx, template)
	if apierrors.IsNotFound(err) {
		return wait, nil
	}
	if err != nil {
		return recon.Result{}, err
	}
	// A pending scale request must not change the voter count used for Raft checks.
	cluster = cluster.DeepCopy()
	cluster.Spec.Replicas = *sts.Spec.Replicas
	if target != nil {
		if template.replacementInProgress(target, ordinal) {
			return wait, nil
		}
		if err := m.CheckVoterRollout(ctx, logger, cluster, sts, target.Name, true); err != nil {
			return m.voterRolloutHeld(logger, cluster, target.Name, err)
		}
	}
	if template.repair != "" {
		return m.reconcileVoterTemplateRepair(ctx, logger, cluster, sts, target)
	}
	return m.advanceVoterPartition(ctx, logger, sts, ordinal)
}

func (v voterTemplate) replacementInProgress(pod *corev1.Pod, ordinal int32) bool {
	if v.repair != "" {
		return pod.DeletionTimestamp != nil
	}
	// Raising the partition could recreate an upgraded Pod at its previous revision.
	return v.ordinalReleased(ordinal)
}

// An ordinary rollout releases the highest ordinal on an old revision.
// An OnDelete repair prefers an unavailable Pod on an old revision.
// Skip slow Pods on the desired revision, including after a controller restart.
// With no target, return zero to clear the rolling partition.
func (m *Manager) nextVoterReplacement(ctx context.Context, template voterTemplate) (*corev1.Pod, int32, error) {
	sts := template.sts
	var target *corev1.Pod
	var next int32
	for ordinal := *sts.Spec.Replicas - 1; ordinal >= 0; ordinal-- {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		if err := m.reader.Get(ctx, key, pod); err != nil {
			return nil, 0, err
		}
		if pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision {
			continue
		}
		if template.repair == "" || pod.DeletionTimestamp != nil || !isPodReady(pod) {
			return pod, ordinal, nil
		}
		if target == nil {
			target, next = pod, ordinal
		}
	}
	return target, next, nil
}

func (m *Manager) advanceVoterPartition(
	ctx context.Context, logger logr.Logger, sts *appsv1.StatefulSet, partition int32,
) (recon.Result, error) {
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
