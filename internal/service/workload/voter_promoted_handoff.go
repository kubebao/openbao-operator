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
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (v voterTemplate) promotionCandidate(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet) bool {
	existing := v.sts
	if cluster.Status.Upgrade != nil || v.repair != "" || v.deferred || v.retry != "" ||
		existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false
	}
	settled := settledPromotion(cluster, existing)
	if existing.Status.CurrentRevision != existing.Status.UpdateRevision {
		return settled || apiequality.Semantic.DeepDerivative(desired.Spec.Template, existing.Spec.Template)
	}
	if !settled || existing.Status.CurrentRevision == "" || !handoffGeneration(cluster, existing) {
		return false
	}
	// The rolling configuration can create the first distinct revision.
	// Defer it before publishing the template, even if all promoted voters
	// still match the OnDelete template. Leave image changes and requested
	// restarts to their own rollout paths.
	current, next := &existing.Spec.Template, &desired.Spec.Template
	return current.Annotations[configHashAnnotation] != next.Annotations[configHashAnnotation] &&
		current.Annotations[constants.AnnotationRestartAt] == next.Annotations[constants.AnnotationRestartAt] &&
		portworkload.OpenBaoContainerImage(&current.Spec) == portworkload.OpenBaoContainerImage(&next.Spec)
}

func settledPromotion(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) bool {
	promoted := cluster.Status.BlueGreen
	return promoted != nil && promoted.Phase == openbaov1alpha1.PhaseIdle && promoted.BlueRevision != "" &&
		existing.Name == cluster.Name+"-"+promoted.BlueRevision && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		*existing.Spec.Replicas == cluster.Spec.Replicas && existing.Status.ObservedGeneration >= existing.Generation &&
		existing.Status.Replicas == *existing.Spec.Replicas && allReplicasCurrentAndReady(existing)
}

// Workload can publish the request on OnDelete before AdminOps accepts it.
// A subsequent generation then represents a separate request.
func handoffGeneration(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) bool {
	source := existing.Annotations[constants.AnnotationClusterGeneration]
	if pending := existing.Annotations[constants.AnnotationVoterHandoffGeneration]; pending != "" {
		return pending == source && pending == strconv.FormatInt(cluster.Generation, 10)
	}
	return source == strconv.FormatInt(cluster.Generation-1, 10)
}

// Only an idle handoff with matching revisions needs an admission preview.
// Kubernetes resolves defaults, list merge keys and fields shared with other
// managers. An unavailable preview must not authorize a replacement.
func (m *Manager) idlePromotion(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, v voterTemplate, desired *appsv1.StatefulSet,
) (bool, error) {
	if !v.promotionCandidate(cluster, desired) {
		return false, nil
	}
	if v.sts.Status.CurrentRevision != v.sts.Status.UpdateRevision {
		return true, nil
	}
	admitted, err := m.previewTemplate(ctx, cluster, v.sts, desired)
	if err != nil {
		return false, err
	}
	return onlyPromotionConfigChanged(v.sts, admitted), nil
}

func (m *Manager) previewTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet,
) (*corev1.PodTemplateSpec, error) {
	response, err := m.applyStatefulSet(ctx, client.NewDryRunClient(m.client), cluster, existing, desired.DeepCopy())
	if err != nil {
		return nil, fmt.Errorf("preview StatefulSet %s: %w", existing.Name, err)
	}
	if response.UID != existing.UID {
		return nil, fmt.Errorf("StatefulSet %s changed during publication preview", existing.Name)
	}
	return &response.Spec.Template, nil
}

// Reproduce the allowed differences on the observed, already defaulted Pod.
func onlyPromotionConfigChanged(existing *appsv1.StatefulSet, admitted *corev1.PodTemplateSpec) bool {
	expected := existing.DeepCopy()
	metav1.SetMetaDataAnnotation(&expected.Spec.Template.ObjectMeta, configHashAnnotation, admitted.Annotations[configHashAnnotation])
	// Reproduce the ConfigMap key and init input that bindConfig
	// derives from the new hash. The running template can already be bound.
	if volume, ok := statefulSetVolume(existing, configVolumeName); ok && volume.ConfigMap != nil {
		for i := range expected.Spec.Template.Spec.InitContainers {
			c := &expected.Spec.Template.Spec.InitContainers[i]
			if c.Name == configInitContainerName {
				c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == constants.EnvConfigSourceHash })
			}
		}
		bindConfig(existing, expected, volume.ConfigMap.Name)
	}
	return apiequality.Semantic.DeepEqual(&expected.Spec.Template, admitted)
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
		err := m.checkPromotedVoters(ctx, cluster, existing)
		return err == nil, err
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

func (m *Manager) checkPromotedVoters(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) error {
	if !portworkload.RepairableVoterPromotion(cluster, existing) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	var unavailable bool
	for ordinal := range *existing.Spec.Replicas {
		pod, err := m.voterPod(ctx, existing, fmt.Sprintf("%s-%d", existing.Name, ordinal))
		if err != nil {
			return err
		}
		if !portworkload.MatchesPromotedVoter(existing, pod) {
			return portworkload.ErrVoterTemplateRolloutPending
		}
		if !portworkload.PodReady(pod) {
			if unavailable {
				return portworkload.ErrVoterTemplateRolloutPending
			}
			unavailable = true
		}
	}
	return nil
}
