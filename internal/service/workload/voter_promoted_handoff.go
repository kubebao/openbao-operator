package workload

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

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
	if !retainsPromotionInputs(expected, desired) {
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

type promotionFieldOwners struct {
	applied, others *fieldpath.Set
}

func readPromotionFieldOwners(sts *appsv1.StatefulSet) promotionFieldOwners {
	owners := promotionFieldOwners{applied: fieldpath.NewSet(), others: fieldpath.NewSet()}
	for _, entry := range sts.ManagedFields {
		if entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		fields := fieldpath.NewSet()
		if err := fields.FromJSON(entry.FieldsV1.GetRawReader()); err != nil {
			continue
		}
		// If reconciliation stopped after Create, ApplyObserved converts
		// this manager's Update fields to Apply before removing omissions.
		if entry.Manager == constants.FieldOwnerOpenBaoOperator {
			owners.applied = owners.applied.Union(fields)
		} else {
			owners.others = owners.others.Union(fields)
		}
	}
	return owners
}

// A shared merge key can survive while server-side apply removes an
// operator-owned value. Check each applied leaf under the omitted entry.
func (owners promotionFieldOwners) retainsEntry(path fieldpath.Path) bool {
	if !owners.others.Has(path) {
		return false
	}
	applied, others := owners.applied, owners.others
	for _, part := range path {
		applied, others = applied.WithPrefix(part), others.WithPrefix(part)
	}
	for leaf := range applied.Leaves().All() {
		if !others.Has(leaf) {
			return false
		}
	}
	return true
}

// Only filter the private comparison copy. Other managers can retain
// fields that Workload omits from its next apply.
func retainsPromotionInputs(expected, desired *appsv1.StatefulSet) bool {
	from, to := &expected.Spec.Template, &desired.Spec.Template
	owners := readPromotionFieldOwners(expected)
	a, b := &from.Spec, &to.Spec
	refs := fieldpath.MakePathOrDie("spec", "template", "spec", "imagePullSecrets")
	volumes := fieldpath.MakePathOrDie("spec", "template", "spec", "volumes")
	a.ImagePullSecrets = promotionEntries(a.ImagePullSecrets, b.ImagePullSecrets, owners, refs, "name",
		func(ref corev1.LocalObjectReference) string { return ref.Name })
	a.Volumes = promotionEntries(a.Volumes, b.Volumes, owners, volumes, "name", func(v corev1.Volume) string { return v.Name })
	if len(a.ImagePullSecrets) != len(b.ImagePullSecrets) || len(a.Volumes) != len(b.Volumes) ||
		!retainsContainerInputs(a.Containers, b.Containers, "containers", owners) ||
		!retainsContainerInputs(a.InitContainers, b.InitContainers, "initContainers", owners) {
		return false
	}
	same := func(field string, current, next map[string]string) bool {
		for key, value := range next {
			if old, ok := current[key]; !ok || old != value {
				return false
			}
		}
		for key := range current {
			if _, ok := next[key]; !ok && !owners.others.Has(fieldpath.MakePathOrDie("spec", "template", "metadata", field, key)) {
				return false
			}
		}
		return true
	}
	return same("labels", from.Labels, to.Labels) && same("annotations", from.Annotations, to.Annotations)
}

func retainsContainerInputs(current, desired []corev1.Container, field string, owners promotionFieldOwners) bool {
	if len(current) != len(desired) {
		return false
	}
	for i := range current {
		from, to := &current[i], &desired[i]
		container := fieldpath.KeyByFields("name", from.Name)
		env := fieldpath.MakePathOrDie("spec", "template", "spec", field, container, "env")
		mounts := fieldpath.MakePathOrDie("spec", "template", "spec", field, container, "volumeMounts")
		from.Env = promotionEntries(from.Env, to.Env, owners, env, "name", func(e corev1.EnvVar) string { return e.Name })
		from.VolumeMounts = promotionEntries(from.VolumeMounts, to.VolumeMounts, owners, mounts, "mountPath",
			func(m corev1.VolumeMount) string { return m.MountPath })
		if len(from.Env) != len(to.Env) || len(from.VolumeMounts) != len(to.VolumeMounts) || len(from.Args) != len(to.Args) {
			return false
		}
	}
	return true
}

// DeepDerivative alone accepts removed entries at the end of a list.
// Ignore omitted entries only if another manager preserves the full input.
func promotionEntries[T any](current, desired []T, owners promotionFieldOwners, path fieldpath.Path, key string, id func(T) string) []T {
	if len(current) <= len(desired) {
		return current
	}
	return slices.DeleteFunc(current, func(entry T) bool {
		value := id(entry)
		return !slices.ContainsFunc(desired, func(v T) bool { return id(v) == value }) &&
			owners.retainsEntry(append(path, fieldpath.PathElement{Key: fieldpath.KeyByFields(key, value)}))
	})
}

func sameHandoffRequest(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) bool {
	request := strconv.FormatInt(cluster.Generation, 10)
	return existing.Annotations[constants.AnnotationVoterHandoffGeneration] == request ||
		existing.Annotations[constants.AnnotationClusterGeneration] == request
}

// Keep the image receipt through repeated applies. When the fingerprint
// matches, the normal publication path still checks scale and repair state.
func prepareResolvedPromotion(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) (bool, error) {
	if existing.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+fingerprint {
		if previous := existing.Annotations[constants.AnnotationVoterPreviousImage]; previous != "" {
			desired.Annotations[constants.AnnotationVoterPreviousImage] = previous
		}
		return false, nil
	}
	if !samePromotionWithResolvedImage(cluster, existing, desired) {
		return false, nil
	}
	if existing.Status.ObservedGeneration < existing.Generation {
		return false, portworkload.ErrVoterTemplateRolloutPending
	}
	preservePromotedVoterImage(existing, desired)
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	return true, nil
}

// A retry can resolve the same image tag differently. Preserve the full
// partition only if substituting the prior image reproduces the exact
// template that Workload deferred. A separate edit uses the rollout plan.
func samePromotionWithResolvedImage(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) bool {
	prior := existing.Annotations[constants.AnnotationResolvedMainImage]
	if existing.Spec.Replicas == nil || *existing.Spec.Replicas <= 1 ||
		!sameHandoffRequest(cluster, existing) || !portworkload.DeferredVoterPromotion(cluster, existing) ||
		cluster.Status.CurrentVersion != cluster.Spec.Version || portworkload.NeedsVoterImageCheck(cluster, desired) ||
		desired.Spec.Replicas == nil || *desired.Spec.Replicas != *existing.Spec.Replicas || cluster.Spec.Replicas != *existing.Spec.Replicas {
		return false
	}
	template := desired.Spec.Template.DeepCopy()
	server := workloadContainer(template.Spec.Containers, constants.ContainerBao)
	if server == nil {
		return false
	}
	server.Image = prior
	// The init image is verified independently. Either resolution can
	// change on retry. No other change may inherit the deferred hold.
	init := workloadContainer(template.Spec.InitContainers, configInitContainerName)
	oldInit := workloadContainer(existing.Spec.Template.Spec.InitContainers, configInitContainerName)
	if init != nil && oldInit != nil {
		init.Image = oldInit.Image
	}
	fingerprint, err := voterTemplateFingerprint(template)
	return err == nil && existing.Annotations[constants.AnnotationVoterRolloutTemplate] == deferredVoterTemplate+fingerprint
}

// A later request at the same version supersedes a configuration hold. Publish the
// ordinary fingerprint with the new template, keeping partition one until
// Kubernetes observes that write. A retry of the switch itself stays held.
func prepareSingleVoterChange(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) {
	if cluster.Spec.Replicas != 1 || cluster.Spec.Version != cluster.Status.CurrentVersion ||
		desired.Annotations[constants.AnnotationVoterDigestSource] != "" {
		return
	}
	if desired.Annotations[constants.AnnotationResolvedMainImage] == "" {
		return
	}
	if portworkload.DeferredVoterPromotion(cluster, existing) {
		// Resolving a tag again cannot activate a promotion. Reader ordering
		// can delay an actual restart until a second write in this generation.
		restart := desired.Spec.Template.Annotations[constants.AnnotationRestartAt]
		if sameHandoffRequest(cluster, existing) && (restart == "" || restart == existing.Spec.Template.Annotations[constants.AnnotationRestartAt]) {
			fingerprint = deferredVoterTemplate + fingerprint
		}
	} else if !portworkload.SingleVoterRolloutHeld(cluster, existing) {
		return
	}

	preservePromotedVoterImage(existing, desired)
	// Include the latest fingerprint on every apply under this hold.
	// Omitting it deletes the receipt when a second edit arrives.
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
}

// A return to BlueGreen removes the rolling hold, but does not replace
// the Pods. Carry their recorded image through OnDelete applies and the
// next switch while the same promoted revision remains current. A tag
// fallback can temporarily make the current and update revisions equal.
func keepReversedVoterImage(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) {
	if previous := reversedVoterImage(cluster, existing); previous != "" {
		desired.Annotations[constants.AnnotationVoterPreviousImage] = previous
	}
}

func reversedVoterImage(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) string {
	blue := cluster.Status.BlueGreen
	if blue == nil || blue.BlueRevision == "" || blue.BlueControllerRevision == "" ||
		blue.BlueControllerRevision != existing.Status.CurrentRevision || existing.Name != portworkload.StableVoterStatefulSetName(cluster) {
		return ""
	}
	return existing.Annotations[constants.AnnotationVoterPreviousImage]
}

// The current revision can outlive several image resolutions. Keep the
// original reference until the template returns to it or the hold ends.
func preservePromotedVoterImage(existing, desired *appsv1.StatefulSet) {
	previous := existing.Annotations[constants.AnnotationVoterPreviousImage]
	if previous == "" {
		previous = existing.Annotations[constants.AnnotationResolvedMainImage]
	}
	if previous != "" && previous != desired.Annotations[constants.AnnotationResolvedMainImage] {
		desired.Annotations[constants.AnnotationVoterPreviousImage] = previous
	}
}

// A changed resolution under a deferred promotion is not a version upgrade.
// Require all retained voters to confirm the same original reference before
// allowing the normal repair. Prefix and legacy digest holds keep their checks.
func (m *Manager) allowHeldVoterRepair(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, fingerprint string) (bool, error) {
	if *existing.Spec.Replicas > 1 && existing.Annotations[constants.AnnotationVoterPreviousImage] != "" &&
		cluster.Status.CurrentVersion == cluster.Spec.Version && !portworkload.NeedsVoterImageCheck(cluster, desired) {
		if !portworkload.RepairableVoterPromotion(cluster, existing) {
			return false, portworkload.ErrVoterTemplateRolloutPending
		}
		var unavailable bool
		for ordinal := range *existing.Spec.Replicas {
			pod, err := m.voterPod(ctx, existing, fmt.Sprintf("%s-%d", existing.Name, ordinal))
			if err != nil {
				return false, err
			}
			if !portworkload.MatchesPromotedVoter(existing, pod) {
				return false, portworkload.ErrVoterTemplateRolloutPending
			}
			if !isPodReady(pod) {
				if unavailable {
					return false, portworkload.ErrVoterTemplateRolloutPending
				}
				unavailable = true
			}
		}
		return true, nil
	}
	published, requested, err := m.heldVoterImages(ctx, existing, desired)
	if err != nil {
		return false, err
	}
	if published == portworkload.PrefixUpgrade || desired.Annotations[constants.AnnotationVoterDigestSource] != "" {
		return false, m.prepareHeldVoterTemplate(ctx, cluster, existing, desired, fingerprint, requested)
	}
	return true, nil
}
