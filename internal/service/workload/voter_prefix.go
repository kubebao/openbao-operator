package workload

import (
	"context"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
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
			portworkload.RetainedBlueVoter(cluster, sts)
	}
	// Publish normal voter discovery at the retained size before growth.
	if !portworkload.PromotedVotersHeld(cluster, sts) || v.changesVersion(cluster) || !pendingVersionUpgrade(cluster) {
		return false
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return portworkload.CurrentReplicasReady(sts)
	}
	return v.frozenAtCurrentRevision()
}

// Compare the request with the voters under the partition. The published
// template can already contain the new image, even after a controller restart.
func (m *Manager) heldVoterImages(
	ctx context.Context, existing, desired *appsv1.StatefulSet,
) (published, requested portworkload.PrefixRollout, err error) {
	err = m.checkPoolPods(ctx, existing, func(ordinal int32, pod *corev1.Pod) bool {
		state, request := portworkload.CompareRetainedVoterImages(existing, desired, pod)
		if request == portworkload.PrefixWaiting || (ordinal > 0 && (state != published || request != requested)) {
			return false
		}
		published, requested = state, request
		return true
	})
	if err != nil {
		return 0, 0, err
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
	sameVersion := portworkload.ServesRequestedVersion(cluster)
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
		return m.lockVoterPartition(ctx, cluster, existing, 1)
	}
	return m.lockVoterPartition(ctx, cluster, existing, frozenVoterPartition(cluster, existing))
}

// An interrupted scale-up or a withdrawn upgrade can leave the only voter
// locked. Release it once the template matches the current request.
func (m *Manager) reconcileSingleVoterPartition(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
) (recon.Result, error) {
	if template.singleVoterHeld(cluster) {
		return recon.Result{}, nil
	}
	sts := template.sts
	if err := resourceownership.RequireOwnerProof("resume single voter rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if !observedVoterRevision(sts) {
		return wait, nil
	}
	// Matching images alone cannot release the handoff partition. A later
	// ordinary rollout also needs an observed publication and the live Pod.
	retained := portworkload.RetainedBlueVoter(cluster, sts)
	if retained && !portworkload.ActiveSingleVoterRollout(cluster, sts) {
		return recon.Result{}, nil
	}
	pod, err := m.poolPod(ctx, sts.Namespace, sts.Name+"-0")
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

// A pending version change or an active operation owns the partition.
// Ordinary activation can proceed only on a publication for this request.
func (v voterTemplate) singleVoterHeld(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return portworkload.VoterPartition(v.sts) <= 0 ||
		cluster.Spec.Replicas != 1 || !portworkload.ServesRequestedVersion(cluster) || v.changesVersion(cluster) ||
		cluster.Status.OperationLock != nil || v.sts.DeletionTimestamp != nil ||
		v.hasReplacementHold() || !v.currentGeneration(cluster) || portworkload.DeferredVoterPromotion(cluster, v.sts)
}

func singleVoterReadyForRelease(sts *appsv1.StatefulSet, pod *corev1.Pod, retained bool) bool {
	if pod == nil || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) {
		return false
	}
	// OrderedReady can wait for an unready Pod after release. For a retained
	// voter, require agreement on both the ownership and the observed revision.
	if !retained {
		return true
	}
	image := portworkload.OpenBaoContainerImage(&pod.Spec)
	return image != "" && (image == portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) || image == sts.Annotations[constants.AnnotationVoterPreviousImage]) &&
		pod.UID != "" && portworkload.PodReady(pod) == (sts.Status.ReadyReplicas == 1) &&
		pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.CurrentRevision &&
		resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
}
