package workload

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (v voterTemplate) expandingHeldVoter(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	sts := v.sts
	if cluster.Status.Upgrade != nil || cluster.Spec.Replicas <= *sts.Spec.Replicas || v.hasReplacementHold() {
		return false
	}
	if *sts.Spec.Replicas == 1 {
		// Protect ordinal zero across a strategy change or interrupted expansion.
		return (sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType || portworkload.VoterPartition(sts) > 0) &&
			(portworkload.RetainedBlueVoter(cluster, sts) || portworkload.VersionPrefixDiffers(cluster) || portworkload.HasVoterPrefixHold(sts))
	}
	// Publish normal voter discovery at the retained size before growth.
	if !portworkload.PromotedVotersHeld(cluster, sts) || v.changesVersion(cluster) ||
		(!pendingVersionUpgrade(cluster) && !portworkload.VersionPrefixDiffers(cluster)) {
		return false
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Status.ObservedGeneration >= sts.Generation && sts.Status.Replicas == *sts.Spec.Replicas && allReplicasCurrentAndReady(sts)
	}
	return v.frozenAtCurrentRevision()
}

// Compare the request with the voters under the partition. The published
// template can already contain the new image, even after a controller restart.
func (m *Manager) heldVoterImages(
	ctx context.Context, existing, desired *appsv1.StatefulSet,
) (published, requested portworkload.PrefixRollout, err error) {
	for ordinal := int32(0); ordinal < *existing.Spec.Replicas; ordinal++ {
		pod, err := m.voterPod(ctx, existing, fmt.Sprintf("%s-%d", existing.Name, ordinal))
		if err != nil {
			return 0, 0, err
		}
		state, request := portworkload.CompareRetainedVoterImages(existing, desired, pod)
		if request == portworkload.PrefixWaiting || (ordinal > 0 && (state != published || request != requested)) {
			return 0, 0, portworkload.ErrVoterTemplateRolloutPending
		}
		published, requested = state, request
	}
	return published, requested, nil
}

func (m *Manager) prepareHeldVoterTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet,
	fingerprint string, requested portworkload.PrefixRollout,
) error {
	retained := portworkload.RetainedBlueVoter(cluster, existing)
	// A handoff protects ordinal zero. An image-only edit can still apply to
	// new voters unless an interrupted expansion already locked them.
	sameVersion := cluster.Status.CurrentVersion == cluster.Spec.Version && !portworkload.NeedsVoterImageCheck(cluster, desired)
	keepOriginal := retained && *existing.Spec.Replicas == 1 &&
		(requested == portworkload.PrefixUnchanged || (sameVersion && portworkload.VoterPartition(existing) <= 1))
	if requested == portworkload.PrefixUpgrade && sameVersion && !keepOriginal {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	if !pendingVersionUpgrade(cluster) && (retained || requested == portworkload.PrefixUpgrade) {
		fingerprint = deferredVoterTemplate + fingerprint
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	if keepOriginal {
		// Only ordinal zero stays on the promoted revision. Install the
		// partition before publishing the larger count, even after a retry.
		return m.lockVoterPartition(ctx, cluster, existing, desired, 1)
	}
	return m.lockVoterPartition(ctx, cluster, existing, desired, frozenVoterPartition(cluster, existing))
}

// An interrupted scale-up or image change can leave the only voter locked
// before publication. After withdrawal, wait for the requested generation
// and matching images. A pending prefix edit still belongs to AdminOps.
func (m *Manager) reconcileSingleVoterPartition(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	if singleVoterHeld(cluster, sts) {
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
	pod, err := m.voterPod(ctx, sts, sts.Name+"-0")
	if err != nil {
		return wait, err
	}
	if !singleVoterReadyForRelease(sts, pod, retained) {
		return wait, nil
	}
	if err := m.checkActivation(ctx, logger, cluster, sts, pod); err != nil {
		return m.voterRolloutHeld(logger, cluster, pod, err)
	}
	return m.advanceVoterPartition(ctx, logger, sts, 0)
}

func (m *Manager) voterPod(ctx context.Context, sts *appsv1.StatefulSet, name string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

// The UID-bound hold permits reader recovery only. AdminOps still requires
// the normal publication evidence before it can release a voter.
func (v voterTemplate) canRestoreReaderImage(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if v.hasReplacementHold() || !v.frozenAtCurrentRevision() {
		return false
	}
	if v.singleVoterPrefixHold(cluster) {
		source, ok := v.observedSourceGeneration(cluster)
		return ok && source < cluster.Generation && v.hasDistinctRevisions()
	}
	return v.heldPrefixImage(cluster) && v.observedFrozen(cluster)
}

// A prefix edit can reach the readers while every voter still runs the
// original image. Restore the image and its admission labels without applying
// a replica edit or releasing a voter. A rollback across versions needs recovery.
func (m *Manager) restoreReaderImage(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired, reads *appsv1.StatefulSet, readers []*corev1.Pod,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	if !template.canRestoreReaderImage(cluster) ||
		image == "" || image == template.image || image != portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec) {
		return nil
	}
	published, requested, err := m.heldVoterImages(ctx, template.sts, desired)
	if err != nil || published != portworkload.PrefixUpgrade || requested != portworkload.PrefixUnchanged {
		return err
	}
	if err := m.verifyReaderVersions(ctx, cluster, image, readers); err != nil {
		return err
	}
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return fmt.Errorf("confirm reader image withdrawal: %w", err)
	}
	if live.UID != cluster.UID || live.Generation != cluster.Generation || live.Status.OperationLock != nil ||
		live.Annotations[constants.AnnotationRestoreHold] != "" ||
		!template.withdrawalRequested(live, image) || live.Status.CurrentVersion != cluster.Status.CurrentVersion {
		return nil
	}
	voters := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(template.sts), voters); err != nil {
		return fmt.Errorf("confirm frozen voters before reader image withdrawal: %w", err)
	}
	if voters.UID != template.sts.UID || voters.ResourceVersion != template.sts.ResourceVersion {
		return nil
	}
	pod := &reads.Spec.Template.Spec
	bao := workloadContainer(pod.Containers, constants.ContainerBao)
	if bao == nil {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	before := reads.DeepCopy()
	// Restore both managed images and the profile together. Admission
	// checks init containers too when Hardened requires image digests.
	if reads.Labels == nil {
		reads.Labels = make(map[string]string)
	}
	if live.Spec.Profile == openbaov1alpha1.ProfileDevelopment {
		delete(reads.Labels, constants.LabelOpenBaoDigestEnforcement)
	}
	security.AddManagedWorkloadSecurityLabels(reads.Labels, live)
	reads.Annotations[constants.AnnotationResolvedMainImage] = image
	bao.Image = image
	if security.ManagedWorkloadDigestEnforcementRequired(live) {
		init := workloadContainer(pod.InitContainers, configInitContainerName)
		verified := workloadContainer(desired.Spec.Template.Spec.InitContainers, configInitContainerName)
		if init != nil {
			if verified == nil || verified.Image == "" {
				return portworkload.ErrVoterTemplateRolloutPending
			}
			init.Image = verified.Image
		}
	}
	if err := m.recheckReaderPods(ctx, before, readers); err != nil {
		return err
	}
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, reads, patch); err != nil {
		return fmt.Errorf("restore reader image after prefix withdrawal: %w", err)
	}
	return nil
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

// AdminOps can start an upgrade and lower the partition after Workload
// reads the cluster. Before retiring a matching deferred template's source,
// check the upgrade status after observing the StatefulSet.
func (m *Manager) keepBoundVoterDigest(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
	template voterTemplate, desired *appsv1.StatefulSet,
) error {
	source := template.sts.Annotations[constants.AnnotationVoterDigestSource]
	if !template.deferred || source == "" || desired.Annotations[constants.AnnotationVoterDigestSource] != "" {
		return nil
	}
	if cluster.Status.Upgrade == nil {
		live := &openbaov1alpha1.OpenBaoCluster{}
		if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
			return fmt.Errorf("check upgrade status before clearing voter digest: %w", err)
		}
		if live.UID != cluster.UID || live.Generation != cluster.Generation || live.DeletionTimestamp != nil {
			return portworkload.ErrVoterTemplateRolloutPending
		}
		if live.Status.Upgrade == nil {
			return nil
		}
	}
	desired.Annotations[constants.AnnotationVoterDigestSource] = source
	return nil
}

// A legacy digest does not identify its original tag. Save the original
// image with the partition and template so AdminOps can check the Pods
// even when the version strings match. This does not transfer ownership
// of a partition retained from BlueGreen.
func prepareLegacyVoterDigest(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) error {
	delete(desired.Annotations, constants.AnnotationVoterDigestSource)
	previous := legacyVoterDigest(cluster, existing, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec))
	if previous == "" {
		return nil
	}
	if cluster.Status.CurrentVersion == "" || existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	desired.Annotations[constants.AnnotationVoterDigestSource] = previous
	return nil
}

func legacyVoterDigest(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, requested string) string {
	current := cluster.Status.CurrentVersion
	if cluster.Status.Upgrade != nil {
		return ""
	}
	previous := existing.Annotations[constants.AnnotationVoterDigestSource]
	if previous == "" {
		// An older controller could lock the default image before saving
		// its source. Only a hold for this StatefulSet can recover that
		// handoff after the user pins the target.
		locked := portworkload.HasVoterPrefixHold(existing) && portworkload.VoterPartition(existing) >= *existing.Spec.Replicas
		if (cluster.Spec.Image != "" && !locked) || existing.Annotations[constants.AnnotationVoterTemplateVersion] != "" ||
			(current != "" && current != cluster.Spec.Version) {
			return ""
		}
		previous = existing.Annotations[constants.AnnotationResolvedMainImage]
		if previous != portworkload.OpenBaoContainerImage(&existing.Spec.Template.Spec) {
			return ""
		}
	} else if portworkload.VoterPartition(existing) < *existing.Spec.Replicas {
		return ""
	}
	if !strings.Contains(previous, "@sha256:") || previous == requested {
		return ""
	}
	return previous
}

// A pending version change or an active operation owns the partition.
// Ordinary activation can proceed only on a publication for this request.
func singleVoterHeld(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return portworkload.VoterPartition(sts) <= 0 ||
		cluster.Spec.Replicas != 1 || cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion != cluster.Spec.Version ||
		cluster.Status.OperationLock != nil || sts.DeletionTimestamp != nil ||
		readVoterTemplate(sts).hasReplacementHold() ||
		sts.Annotations[constants.AnnotationClusterGeneration] != strconv.FormatInt(cluster.Generation, 10)
}

func singleVoterReadyForRelease(sts *appsv1.StatefulSet, pod *corev1.Pod, retained bool) bool {
	switch portworkload.CompareVoterImage(sts, pod) {
	case portworkload.PrefixUnchanged:
	case portworkload.PrefixUpgrade:
		// Only the prior image recorded on an ordinary template is eligible.
		if !retained || sts.Annotations[constants.AnnotationVoterPreviousImage] != portworkload.OpenBaoContainerImage(&pod.Spec) {
			return false
		}
	case portworkload.PrefixWaiting:
		return false
	default:
		return false
	}
	// OrderedReady can wait for an unready Pod after release. For a retained
	// voter, require agreement on both the ownership and the observed revision.
	if !retained {
		return true
	}
	return pod.UID != "" && portworkload.PodReady(pod) == (sts.Status.ReadyReplicas == 1) &&
		pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.CurrentRevision &&
		resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
}
