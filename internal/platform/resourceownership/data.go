package resourceownership

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// RetainedData checks storage before creating or growing a pool. A StatefulSet
// reuses claims by name, even if they have lost their labels. Read metadata
// directly from the API server so a stale cache cannot authorize a new bootstrap.
func RetainedData(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, pool string) ([]metav1.PartialObjectMetadata, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaimList"))
	if err := reader.List(ctx, list, client.InNamespace(cluster.Namespace)); err != nil {
		return nil, fmt.Errorf("check retained data in namespace %s: %w", cluster.Namespace, err)
	}
	var claims []metav1.PartialObjectMetadata
	bootstrap := !cluster.Status.Initialized && pool != resourceidentity.ReadReplicaStatefulSetName(cluster)
	for i := range list.Items {
		pvc := &list.Items[i]
		if _, match := resourceidentity.DataClaimOrdinal(pool, pvc.Name); match || (bootstrap && otherPoolData(cluster, pvc)) {
			claims = append(claims, *pvc)
		}
	}
	return claims, nil
}

// A surviving reader or an earlier BlueGreen revision can be the only trace
// of initialization. The first publication must account for these claims too.
func otherPoolData(cluster *api.OpenBaoCluster, pvc *metav1.PartialObjectMetadata) bool {
	if _, match := resourceidentity.DataClaimOrdinal(cluster.Name, pvc.Name); match {
		return true
	}
	if _, match := resourceidentity.DataClaimOrdinal(resourceidentity.ReadReplicaStatefulSetName(cluster), pvc.Name); match {
		return true
	}
	return strings.HasPrefix(pvc.Name, constants.VolumeData+"-"+cluster.Name+"-") && HasOwnerUIDAnnotation(pvc, cluster)
}
