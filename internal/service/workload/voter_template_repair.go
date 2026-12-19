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
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Readers can run the target image before AdminOps releases a voter. Check
// the live pool even if the withdrawal also removes it from the spec.
func (m *Manager) guardReadPoolOnWithdrawal(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired *appsv1.StatefulSet,
) error {
	if !template.withdrawalRequested(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)) {
		return nil
	}
	held := fmt.Errorf("%w: cannot confirm that the read pool is on the original OpenBao image", portworkload.ErrVoterTemplateRolloutPending)
	reads := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	if err := m.reader.Get(ctx, key, reads); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check read workload before upgrade withdrawal: %w", err)
		}
		status := cluster.Status.ReadReplicas
		// With one voter a new pool can still start after withdrawal. No
		// reader template exists to restore on this pass.
		if (!template.singleVoterPrefixHold(cluster) && cluster.Spec.ReadReplicas != nil && cluster.Spec.ReadReplicas.Replicas > 0) ||
			(status != nil && (status.RegisteredReplicas > 0 || status.ReadyReplicas > 0 || status.Storage.BoundPVCs > 0)) {
			return held
		}
		return nil
	}
	requested := desired.Annotations[constants.AnnotationResolvedMainImage]
	published := reads.Annotations[constants.AnnotationResolvedMainImage]
	if requested == "" || published == "" || published != portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec) ||
		reads.DeletionTimestamp != nil ||
		!resourceownership.HasManagedControllerOwnerProof(reads, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return held
	}
	// At zero replicas no Pod can report an image. If the user has
	// re-enabled the drained pool, restore its template before scaling up.
	if reads.Spec.Replicas != nil && *reads.Spec.Replicas == 0 {
		if !readPoolDrained(cluster, reads) {
			return held
		}
		if published == requested || cluster.Spec.ReadReplicas == nil || cluster.Spec.ReadReplicas.Replicas == 0 {
			return nil
		}
	} else if published == requested || published != template.image {
		// The voters can have a second target while the readers still have
		// the first one. Require a matching server registration on every
		// reader before restoring an image other than the held voter target.
		confirmed, err := m.readersOnImage(ctx, reads, published, cluster.Status.CurrentVersion, published != requested)
		if err != nil {
			return err
		}
		if !confirmed {
			return held
		}
		if published == requested {
			return nil
		}
	}
	if err := m.restoreReaderImage(ctx, cluster, template, desired, reads); err != nil {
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

func (m *Manager) readersOnImage(
	ctx context.Context, reads *appsv1.StatefulSet, image, version string, requireRegistration bool,
) (bool, error) {
	if reads.Spec.Replicas == nil || *reads.Spec.Replicas <= 0 ||
		reads.Status.ObservedGeneration < reads.Generation || reads.Status.CurrentRevision == "" ||
		reads.Status.CurrentRevision != reads.Status.UpdateRevision ||
		reads.Status.Replicas != *reads.Spec.Replicas || !allReplicasCurrentAndReady(reads) {
		return false, nil
	}
	for ordinal := range *reads.Spec.Replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: reads.Namespace, Name: fmt.Sprintf("%s-%d", reads.Name, ordinal)}
		if err := m.reader.Get(ctx, key, pod); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("check reader %s before upgrade withdrawal: %w", key.Name, err)
		}
		actual, registered := observedPodImage(reads, pod, version)
		if actual != image || !isPodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != reads.Status.CurrentRevision ||
			(requireRegistration && !registered) {
			return false, nil
		}
	}
	return true, nil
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
		if pod.DeletionTimestamp != nil || !isPodReady(pod) {
			return nil
		}
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

// Keep OnDelete until all repaired voters pass the final Raft check.
func (m *Manager) reconcileVoterTemplateRepair(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) (recon.Result, error) {
	if target != nil {
		if err := m.client.Delete(ctx, target, client.Preconditions{UID: &target.UID, ResourceVersion: &target.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
			return recon.Result{}, err
		}
		logger.Info("Replacing voter for corrected template", "pod", target.Name, "uid", target.UID)
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.finishVoterTemplateRepair(ctx, logger, cluster, sts)
}

func (m *Manager) finishVoterTemplateRepair(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	// The requested reduction must not change the voter count for the final Raft check.
	if cluster.Spec.Replicas != *sts.Spec.Replicas {
		cluster = cluster.DeepCopy()
		cluster.Spec.Replicas = *sts.Spec.Replicas
	}
	if err := m.CheckVoterRollout(ctx, logger, cluster, sts, "", false); err != nil {
		return m.voterRolloutHeld(logger, cluster, "", err)
	}
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return recon.Result{}, err
	}
	if live.UID != sts.UID || live.Generation != sts.Generation || live.Status.UpdateRevision != sts.Status.UpdateRevision {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	updated := live.DeepCopy()
	partition := int32(0)
	updated.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	delete(updated.Annotations, constants.AnnotationVoterTemplateRepair)
	delete(updated.Annotations, constants.AnnotationVoterRolloutObservation)
	if err := m.client.Patch(ctx, updated, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
