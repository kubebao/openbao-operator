package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Readers can run the target image before AdminOps releases a voter. Check
// the live pool even if the withdrawal also removes it from the spec.
func (m *Manager) guardPoolsOnWithdrawal(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired *appsv1.StatefulSet,
) error {
	if !template.withdrawalRequested(cluster) {
		return nil
	}
	// A single voter can grow before Workload restores the fingerprint.
	// Verify that every original and new voter still serves the requested image.
	if template.marker == "" && *template.sts.Spec.Replicas > 1 {
		image := portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)
		if err := m.currentPodsOnImage(ctx, template.sts, image, cluster.Status.CurrentVersion); err != nil {
			return err
		}
	}
	reads := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	err := m.reader.Get(ctx, key, reads)
	switch {
	case apierrors.IsNotFound(err):
		return m.checkMissingReadPool(ctx, cluster, template, key.Name)
	case err != nil:
		return fmt.Errorf("check read workload before upgrade withdrawal: %w", err)
	case reads.DeletionTimestamp != nil,
		!resourceownership.HasManagedControllerOwnerProof(reads, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")):
		return fmt.Errorf("%w: cannot confirm read pool ownership for withdrawal", portworkload.ErrVoterTemplateRolloutPending)
	default:
		return m.checkReadersBeforeWithdrawal(ctx, cluster, desired, reads)
	}
}

// Withdrawal cannot roll a reader back. Every reader must still run the
// original image, or the previous read pool must have drained.
func (m *Manager) checkReadersBeforeWithdrawal(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, desired, reads *appsv1.StatefulSet,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	drained := ptr.Deref(reads.Spec.Replicas, 1) == 0
	if drained && readPoolDrained(cluster, reads) && portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}
	if image == "" || image != reads.Annotations[constants.AnnotationResolvedMainImage] ||
		image != portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec) ||
		(drained && !readPoolDrained(cluster, reads)) ||
		(!drained && reads.Status.CurrentRevision != reads.Status.UpdateRevision) {
		return fmt.Errorf("%w: cannot confirm that the read pool is on the original OpenBao image", portworkload.ErrVoterTemplateRolloutPending)
	}
	if drained {
		return nil
	}
	return m.currentPodsOnImage(ctx, reads, image, cluster.Status.CurrentVersion)
}

// A zero-sized pool can retain storage. For a missing pool, even a
// reported claim is evidence of a previous installation.
func readPoolDrained(cluster *openbaov1alpha1.OpenBaoCluster, reads *appsv1.StatefulSet) bool {
	status := ptr.Deref(cluster.Status.ReadReplicas, openbaov1alpha1.ReadReplicaStatus{})
	if max(ptr.Deref(status.RegisteredReplicas, 0), ptr.Deref(status.ReadyReplicas, 0), ptr.Deref(status.HealthyReplicas, 0)) > 0 {
		return false
	}
	if reads == nil {
		return status.Storage.BoundPVCs <= 0
	}
	return portworkload.CurrentReplicasReady(reads) && reads.Status.AvailableReplicas == 0 && reads.Status.UpdatedReplicas == 0
}

// Status can lag behind a deleted StatefulSet. Only treat a requested pool
// as new if Raft contains exactly the frozen voters and no reader Pod or
// data claim remains, including resources with missing labels.
func (m *Manager) checkMissingReadPool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, set string) error {
	held := fmt.Errorf("%w: cannot confirm that the previous read pool has drained", portworkload.ErrVoterTemplateRolloutPending)
	if !readPoolDrained(cluster, nil) {
		return held
	}
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}
	if !template.canWithdrawVoters(cluster) || m.raftMembership == nil {
		return held
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := m.reader.List(ctx, pods, client.InNamespace(cluster.Namespace)); err != nil {
		return fmt.Errorf("check for remaining readers: %w", err)
	}
	for i := range pods.Items {
		if _, found := resourceidentity.StatefulSetPodOrdinal(set, pods.Items[i].Name); found {
			return held
		}
	}
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, set)
	if err != nil {
		return err
	}
	if len(claims) != 0 {
		return held
	}
	config, err := m.raftMembership.ReadRaftConfiguration(ctx, logr.FromContextOrDiscard(ctx), cluster)
	if err != nil {
		return fmt.Errorf("confirm Raft membership before adding readers: %w", err)
	}
	members, err := portopenbao.MembersByPod(cluster, config)
	count := *template.sts.Spec.Replicas
	if err != nil || len(members) != int(count) || !members.HasVoters(template.sts.Name, count) {
		return held
	}
	return nil
}
