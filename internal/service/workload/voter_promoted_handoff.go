package workload

import (
	"context"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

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
	server := portworkload.FindContainer(template.Spec.Containers, constants.ContainerBao)
	if server == nil {
		return false
	}
	server.Image = prior
	// The init image is verified independently. Either resolution can
	// change on retry. No other change may inherit the deferred hold.
	init := portworkload.FindContainer(template.Spec.InitContainers, configInitContainerName)
	oldInit := portworkload.FindContainer(existing.Spec.Template.Spec.InitContainers, configInitContainerName)
	if init != nil && oldInit != nil {
		init.Image = oldInit.Image
	}
	fingerprint, err := portworkload.TemplateFingerprint(template)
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
	unavailable := 0
	return m.checkPoolPods(ctx, existing, func(_ int32, pod *corev1.Pod) bool {
		if !portworkload.PodReady(pod) {
			unavailable++
		}
		return unavailable <= 1 && portworkload.MatchesPromotedVoter(existing, pod)
	})
}
