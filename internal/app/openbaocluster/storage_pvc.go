package openbaocluster

import (
	"context"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// A claim belongs to one named pool in the observed cluster incarnation.
type dataClaim struct {
	pvc     *corev1.PersistentVolumeClaim
	reader  bool
	ordinal int64
}

func listClusterPVCs(ctx context.Context, r client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) ([]dataClaim, error) {
	var list corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &list, client.InNamespace(cluster.Namespace), client.MatchingLabels{labelOpenBaoCluster: cluster.Name}); err != nil {
		wrapped := fmt.Errorf("failed to list PVCs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
			return nil, operatorerrors.WrapTransientKubernetesAPI(wrapped)
		}
		return nil, wrapped
	}
	claims := make([]dataClaim, 0, len(list.Items))
	for i := range list.Items {
		pvc := &list.Items[i]
		pool, ordinal := portworkload.DataClaimPool(cluster, pvc.Name)
		if pool != "" && pvc.DeletionTimestamp.IsZero() && resourceownership.HasOwnerProof(pvc, cluster) {
			claims = append(claims, dataClaim{pvc: pvc, reader: pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica, ordinal: ordinal})
		}
	}
	return claims, nil
}

// upgradeStorageReady checks the claims still in service, including voters
// whose requested removal follows the upgrade. A larger request alone does
// not prove that the provisioner and the filesystem have finished expanding.
func (r *infraReconciler) upgradeStorageReady(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, pools ...guardedStatefulSet) (bool, error) {
	claims, err := listClusterPVCs(ctx, r.infraReader(), cluster)
	if err != nil {
		return false, err
	}
	for _, pool := range pools {
		if pool.sts == nil || pool.sts.Spec.Replicas == nil || pool.spec.Replicas == 0 {
			continue
		}
		storage, err := portworkload.ResolveDataStorage(&cluster.Spec, pool.spec.Pool)
		if err != nil {
			return false, err
		}
		remaining := *pool.sts.Spec.Replicas
		for _, claim := range claims {
			pvc := claim.pvc
			ordinal, match := resourceidentity.DataClaimOrdinal(pool.sts.Name, pvc.Name)
			if !match || ordinal >= int64(*pool.sts.Spec.Replicas) {
				continue
			}
			if !claim.readyFor(storage) {
				return false, nil
			}
			remaining--
		}
		if remaining != 0 {
			return false, nil
		}
	}
	return true, nil
}

func (claim dataClaim) readyFor(storage portworkload.DataStorage) bool {
	pvc := claim.pvc
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]
	return pvc.Status.Phase == corev1.ClaimBound &&
		requested.Cmp(storage.Size) == 0 && capacity.Cmp(storage.Size) >= 0 &&
		(storage.ClassName == "" || storage.ClassName == ptr.Deref(pvc.Spec.StorageClassName, "")) &&
		!pvcConditionTrue(pvc, corev1.PersistentVolumeClaimResizing, corev1.PersistentVolumeClaimFileSystemResizePending)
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

type claimExpansion struct {
	pvc  *corev1.PersistentVolumeClaim
	size resource.Quantity
}

// Validate both pools before changing either one. A disabled reader pool keeps
// its retained claims, even if the voters now request a different size.
func planExpansions(cluster *openbaov1alpha1.OpenBaoCluster, claims []dataClaim) ([]claimExpansion, error) {
	voter, err := portworkload.ResolveDataStorage(&cluster.Spec, constants.LabelValueOpenBaoWorkloadPoolVoter)
	if err != nil {
		return nil, operatorerrors.WithReason(constants.ReasonStorageInvalidSize, operatorerrors.WrapPermanentConfig(err))
	}
	var reader portworkload.DataStorage
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) > 0 {
		reader, err = portworkload.ResolveDataStorage(&cluster.Spec, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
		if err != nil {
			return nil, operatorerrors.WithReason(constants.ReasonStorageInvalidSize, operatorerrors.WrapPermanentConfig(err))
		}
	}

	var result []claimExpansion
	for _, claim := range claims {
		spec, field := voter, "spec.storage"
		if claim.reader {
			if reader.Size.IsZero() {
				continue
			}
			spec, field = reader, "spec.readReplicas.storage"
		}
		grow, err := assessClaim(claim.pvc, field, spec)
		if err != nil {
			return nil, err
		}
		if grow {
			result = append(result, claimExpansion{pvc: claim.pvc, size: spec.Size})
		}
	}
	return result, nil
}

func assessClaim(pvc *corev1.PersistentVolumeClaim, field string, spec portworkload.DataStorage) (bool, error) {
	class := ptr.Deref(pvc.Spec.StorageClassName, "")
	if spec.ClassName != "" && class != spec.ClassName {
		return false, operatorerrors.WithReason(constants.ReasonStorageClassChangeNotSupported, operatorerrors.WrapPermanentConfig(fmt.Errorf(
			"%s.storageClassName cannot be changed for an existing cluster (PVC %s has %q, desired %q)", field, pvc.Name, class, spec.ClassName)))
	}
	current, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return false, nil
	}
	diff := spec.Size.Cmp(current)
	if diff < 0 {
		return false, operatorerrors.WithReason(constants.ReasonStorageShrinkNotSupported, operatorerrors.WrapPermanentConfig(fmt.Errorf(
			"%s.size cannot be decreased (requested %s but PVC %s already requests %s); revert the change", field, spec.Size.String(), pvc.Name, current.String())))
	}
	return diff > 0, nil
}

func expandPVCs(ctx context.Context, c client.Client, recorder events.EventRecorder, cluster *openbaov1alpha1.OpenBaoCluster, logger logr.Logger, plan []claimExpansion) error {
	for _, change := range plan {
		pvc, desiredQty := change.pvc.DeepCopy(), change.size
		currentQty := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		pvc.Spec.Resources.Requests[corev1.ResourceStorage] = desiredQty
		// Bind the new request to the exact claim version assessed above.
		patch := client.MergeFromWithOptions(change.pvc, client.MergeFromWithOptimisticLock{})
		if err := c.Patch(ctx, pvc, patch); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
				return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("failed to patch PVC %s/%s for resize: %w", pvc.Namespace, pvc.Name, err))
			}
			if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
				return operatorerrors.WithReason(
					constants.ReasonStorageResizeNotSupported,
					operatorerrors.WrapPermanentConfig(fmt.Errorf("PVC %s cannot be expanded to %s: %w", pvc.Name, desiredQty.String(), err)),
				)
			}
			return fmt.Errorf("failed to patch PVC %s/%s for resize: %w", pvc.Namespace, pvc.Name, err)
		}

		logger.Info("Requested PVC storage expansion", "claim", pvc.Name, "desired", desiredQty.String())
		if recorder != nil {
			recorder.Eventf(cluster, nil, corev1.EventTypeNormal, eventReasonPVCResize, eventReasonPVCResize, "Resizing PVC %s from %s to %s", pvc.Name, currentQty.String(), desiredQty.String())
		}
	}

	return nil
}
