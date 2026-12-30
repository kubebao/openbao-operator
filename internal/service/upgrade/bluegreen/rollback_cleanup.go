package bluegreen

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// retireRollbackGreenData runs only after rollback repaired Blue consensus and
// removed Green membership. Removed Raft peers cannot rejoin using their old data.
// Keep the revision recorded until its workload and data claims are absent.
func (m *Manager) retireRollbackGreenData(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	status := cluster.Status.BlueGreen
	if status == nil || status.Phase != openbaov1alpha1.PhaseRollbackCleanup ||
		status.GreenRevision == "" || status.GreenRevision == status.BlueRevision || status.GreenReplicas < 1 {
		return false, fmt.Errorf("discarded Green revision and replica count are required for rollback cleanup")
	}
	if err := resourceownership.RequireOwnerUID(cluster); err != nil {
		return false, err
	}
	greenName := cluster.Name + "-" + status.GreenRevision
	if greenName == resourceidentity.ReadReplicaStatefulSetName(cluster) {
		return false, fmt.Errorf("rollback cleanup cannot retire the read-replica workload")
	}
	if status.Commitment != nil {
		if err := m.verifyBlue(ctx, cluster); err != nil {
			return false, err
		}
		if err := m.checkLiveExecution(ctx, cluster); err != nil {
			return false, err
		}
	}
	gone, err := m.retireGreenStatefulSet(ctx, cluster, greenName)
	if err != nil || !gone {
		return false, err
	}
	return m.retireGreenClaims(ctx, cluster, greenName)
}

func (m *Manager) retireGreenClaims(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, greenName string) (bool, error) {
	pods := &corev1.PodList{}
	reader := m.executionReader()
	if err := reader.List(ctx, pods, client.InNamespace(cluster.Namespace)); err != nil {
		return false, err
	}
	claimSet := constants.VolumeData + "-" + greenName
	if greenDataInUse(pods.Items, greenName, claimSet) {
		return false, nil
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, claims, client.InNamespace(cluster.Namespace)); err != nil {
		return false, err
	}
	discarded, err := discardedGreenClaims(cluster, claims.Items, claimSet)
	if err != nil {
		return false, err
	}
	for _, claim := range discarded {
		if claim.DeletionTimestamp != nil {
			continue
		}
		if err := m.client.Delete(ctx, claim, client.Preconditions{UID: &claim.UID, ResourceVersion: &claim.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	// Observe actual deletion on another reconcile; PVC protection and storage
	// finalizers remain in control of deletion completion.
	return len(discarded) == 0, nil
}

func (m *Manager) retireGreenStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, greenName string) (bool, error) {
	status := cluster.Status.BlueGreen
	sts := &appsv1.StatefulSet{}
	if err := m.executionReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: greenName}, sts); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("delete discarded Green StatefulSet", sts, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return false, err
	}
	if commit := status.Commitment; commit != nil && commit.GreenUID != "" && commit.GreenUID != sts.UID {
		return false, fmt.Errorf("refusing to retire a replacement Green StatefulSet")
	}
	if sts.Spec.Template.Labels[constants.LabelOpenBaoRevision] != status.GreenRevision {
		return false, fmt.Errorf("StatefulSet %s does not identify the discarded Green revision", greenName)
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != status.GreenReplicas {
		return false, fmt.Errorf("StatefulSet %s does not match the recorded Green membership", greenName)
	}
	if sts.DeletionTimestamp != nil {
		return false, nil
	}
	err := m.client.Delete(ctx, sts, client.Preconditions{UID: &sts.UID, ResourceVersion: &sts.ResourceVersion})
	return false, client.IgnoreNotFound(err)
}

// Include terminating Pods and foreign Pods that use the claims. A deletion
// timestamp does not prove that the process has stopped using data.
func greenDataInUse(pods []corev1.Pod, greenName, claimSet string) bool {
	for _, pod := range pods {
		if _, ok := resourceidentity.StatefulSetPodOrdinal(greenName, pod.Name); ok {
			return true
		}
		for _, volume := range pod.Spec.Volumes {
			if pvc := volume.PersistentVolumeClaim; pvc != nil {
				if _, ok := resourceidentity.StatefulSetPodOrdinal(claimSet, pvc.ClaimName); ok {
					return true
				}
			}
		}
	}

	return false
}

// Validate every claim before deleting any of them.
func discardedGreenClaims(cluster *openbaov1alpha1.OpenBaoCluster, claims []corev1.PersistentVolumeClaim, claimSet string) ([]*corev1.PersistentVolumeClaim, error) {
	var discarded []*corev1.PersistentVolumeClaim
	for i := range claims {
		claim := &claims[i]
		ordinal, ok := resourceidentity.StatefulSetPodOrdinal(claimSet, claim.Name)
		if !ok {
			continue
		}
		if ordinal >= int64(cluster.Status.BlueGreen.GreenReplicas) {
			return nil, fmt.Errorf("discarded Green PVC %s is outside the recorded Green membership", claim.Name)
		}
		if !resourceownership.HasOwnerUIDAnnotation(claim, cluster) {
			return nil, fmt.Errorf("discarded Green PVC %s lacks cluster UID ownership", claim.Name)
		}
		for key, value := range resourceidentity.Labels(cluster) {
			if claim.Labels[key] != value {
				return nil, fmt.Errorf("discarded Green PVC %s lacks managed cluster labels", claim.Name)
			}
		}
		discarded = append(discarded, claim)
	}
	return discarded, nil
}
