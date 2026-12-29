package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Readers can run the target image before AdminOps releases a voter. Check
// the live pool even if the withdrawal also removes it from the spec.
func (m *Manager) guardPoolsOnWithdrawal(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired *appsv1.StatefulSet,
) error {
	image := portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)
	if !template.withdrawalRequested(cluster, image) {
		return nil
	}
	// A single voter can grow before Workload restores the fingerprint.
	// Verify that every original and new voter still serves the requested image.
	if template.marker == "" && *template.sts.Spec.Replicas > 1 {
		pods, err := m.currentPodsOnImage(ctx, template.sts, image, cluster.Status.CurrentVersion, false)
		if err != nil {
			return err
		}
		if pods == nil {
			return portworkload.ErrVoterTemplateRolloutPending
		}
	}
	held := fmt.Errorf("%w: cannot confirm that the read pool is on the original OpenBao image", portworkload.ErrVoterTemplateRolloutPending)
	reads := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	if err := m.reader.Get(ctx, key, reads); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check read workload before upgrade withdrawal: %w", err)
		}
		return m.checkMissingReadPool(ctx, cluster, template)
	}
	requested := desired.Annotations[constants.AnnotationResolvedMainImage]
	published := reads.Annotations[constants.AnnotationResolvedMainImage]
	if requested == "" || published == "" || published != portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec) ||
		reads.DeletionTimestamp != nil ||
		!resourceownership.HasManagedControllerOwnerProof(reads, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return held
	}
	var pods []*corev1.Pod
	var err error
	// At zero replicas no Pod can report an image. If the user has
	// re-enabled the drained pool, restore its template before scaling up.
	if reads.Spec.Replicas != nil && *reads.Spec.Replicas == 0 {
		if !readPoolDrained(cluster, reads) {
			return held
		}
		if published == requested || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
			return nil
		}
	} else if published == requested || published != template.image {
		// The voters can have a second target while the readers still have
		// the first one. Require a matching server registration on every
		// reader before restoring an image other than the held voter target.
		if reads.Status.CurrentRevision != reads.Status.UpdateRevision {
			return held
		}
		pods, err = m.currentPodsOnImage(ctx, reads, published, cluster.Status.CurrentVersion, published != requested)
		if err != nil {
			return err
		}
		if pods == nil {
			return held
		}
		if published == requested {
			return nil
		}
	} else {
		pods, err = m.checkHeldReaders(ctx, reads, requested, cluster.Status.CurrentVersion)
		if err != nil {
			return err
		}
	}
	if err := m.restoreReaderImage(ctx, cluster, template, desired, reads, pods); err != nil {
		return err
	}
	return held
}

// readPoolDrained requires the observed removal of every reader. Retained
// storage alone cannot run an OpenBao process.
func readPoolDrained(cluster *openbaov1alpha1.OpenBaoCluster, reads *appsv1.StatefulSet) bool {
	if status := cluster.Status.ReadReplicas; status != nil &&
		(status.RegisteredReplicas > 0 || status.ReadyReplicas > 0 || status.HealthyReplicas > 0) {
		return false
	}
	s := &reads.Status
	return s.ObservedGeneration >= reads.Generation && s.Replicas == 0 &&
		s.ReadyReplicas == 0 && s.AvailableReplicas == 0 && s.CurrentReplicas == 0 && s.UpdatedReplicas == 0
}

func (m *Manager) currentPodsOnImage(
	ctx context.Context, pool *appsv1.StatefulSet, image, version string, requireRegistration bool,
) ([]*corev1.Pod, error) {
	if pool.Spec.Replicas == nil || *pool.Spec.Replicas <= 0 ||
		pool.Status.ObservedGeneration < pool.Generation || pool.Status.CurrentRevision == "" ||
		pool.Status.Replicas != *pool.Spec.Replicas || !allReplicasCurrentAndReady(pool) {
		return nil, nil
	}
	pods := make([]*corev1.Pod, *pool.Spec.Replicas)
	for ordinal := range *pool.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", pool.Name, ordinal)
		pod, err := m.voterPod(ctx, pool, name)
		if err != nil {
			return nil, fmt.Errorf("check %s before upgrade withdrawal: %w", name, err)
		}
		if pod == nil {
			return nil, nil
		}
		pods[ordinal] = pod
		actual, registered := observedPodImage(pool, pod, version)
		if actual == "" || actual != image || !portworkload.PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != pool.Status.CurrentRevision ||
			(requireRegistration && !registered) {
			return nil, nil
		}
	}
	return pods, nil
}

// A new repair needs an unavailable voter. Keep any existing repair or
// deferred promotion active even if all voters have since become Ready.
func (m *Manager) requireVoterTemplateRepair(ctx context.Context, template voterTemplate) error {
	if template.repair != "" || template.deferred {
		return nil
	}
	sts := template.sts
	for ordinal := int32(0); ordinal < *sts.Spec.Replicas; ordinal++ {
		pod := &corev1.Pod{}
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				return portworkload.ErrVoterTemplateRolloutPending
			}
			return err
		}
		if pod.DeletionTimestamp != nil || !portworkload.PodReady(pod) {
			return nil
		}
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

// Keep OnDelete until all repaired voters pass the final Raft check.
func (m *Manager) finishVoterTemplateRepair(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	if err := m.checkActivation(ctx, logger, cluster, sts, nil); err != nil {
		return m.voterRolloutHeld(logger, cluster, nil, err)
	}
	updated := portworkload.WithPartition(sts, 0)
	delete(updated.Annotations, constants.AnnotationVoterTemplateRepair)
	delete(updated.Annotations, constants.AnnotationVoterRolloutObservation)
	if err := resourceapply.PatchVoterRollout(ctx, m.client, sts, updated); err != nil {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
