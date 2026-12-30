package workload

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// DataClaim belongs to one named pool in the observed cluster incarnation.
type DataClaim struct {
	PVC     *corev1.PersistentVolumeClaim
	Reader  bool
	Ordinal int64
}

// ListDataClaims returns live, owned claims for both pools. Retained
// ordinals can outlive a scale-down. Each caller chooses its population.
func ListDataClaims(ctx context.Context, r client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) ([]DataClaim, error) {
	var list corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &list, client.InNamespace(cluster.Namespace), client.MatchingLabels{constants.LabelOpenBaoCluster: cluster.Name}); err != nil {
		wrapped := fmt.Errorf("failed to list PVCs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
			return nil, operatorerrors.WrapTransientKubernetesAPI(wrapped)
		}
		return nil, wrapped
	}
	claims := make([]DataClaim, 0, len(list.Items))
	for i := range list.Items {
		pvc := &list.Items[i]
		pool, ordinal := portworkload.DataClaimPool(cluster, pvc.Name)
		if pool != "" && pvc.DeletionTimestamp.IsZero() && resourceownership.HasOwnerProof(pvc, cluster) {
			claims = append(claims, DataClaim{PVC: pvc, Reader: pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica, Ordinal: ordinal})
		}
	}
	return claims, nil
}

// ReadyFor requires the requested capacity on the bound volume and a
// complete filesystem expansion. The caller must select the correct pool.
func (claim DataClaim) ReadyFor(storage portworkload.DataStorage) bool {
	pvc := claim.PVC
	if pvc == nil || !pvc.DeletionTimestamp.IsZero() || pvc.Status.Phase != corev1.ClaimBound {
		return false
	}
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]
	return requested.Cmp(storage.Size) == 0 && capacity.Cmp(storage.Size) >= 0 &&
		(storage.ClassName == "" || storage.ClassName == ptr.Deref(pvc.Spec.StorageClassName, "")) &&
		!pvcConditionTrue(pvc, corev1.PersistentVolumeClaimResizing, corev1.PersistentVolumeClaimFileSystemResizePending)
}

// FileSystemResizePending reports whether Kubernetes needs a Pod restart.
func FileSystemResizePending(pvc *corev1.PersistentVolumeClaim) bool {
	return pvcConditionTrue(pvc, corev1.PersistentVolumeClaimFileSystemResizePending)
}

func pvcConditionTrue(pvc *corev1.PersistentVolumeClaim, kinds ...corev1.PersistentVolumeClaimConditionType) bool {
	if pvc == nil || pvc.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pvc.Status.Conditions {
		if condition.Status == corev1.ConditionTrue && slices.Contains(kinds, condition.Type) {
			return true
		}
	}
	return false
}
