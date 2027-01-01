package openbaocluster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestExpandOnlyObservedClaims(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "release-1"},
		Spec: api.OpenBaoClusterSpec{Storage: api.StorageConfig{Size: "12Gi"}}}
	for _, tt := range []struct {
		name     string
		conflict bool
	}{
		{"data-test-0", true}, {"data-test-extra-0", false}, {"data-test-01", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: cluster.Namespace, Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name}},
				Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				}},
			}
			markStorageTestPVC(cluster, pvc)
			c := fake.NewClientBuilder().WithObjects(pvc).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					// A second writer expands the same volume after the list.
					require.True(t, tt.conflict)
					next := &corev1.PersistentVolumeClaim{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), next))
					next.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("20Gi")
					require.NoError(t, c.Update(ctx, next))
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := NewStorageReconciler(StorageDependencies{Resources: StorageResourceRuntime{Client: c}})
			_, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
			desired := "10Gi"
			if tt.conflict {
				require.Error(t, err)
				desired = "20Gi"
			} else {
				require.NoError(t, err)
			}
			got := &corev1.PersistentVolumeClaim{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), got))
			require.Equal(t, desired, got.Spec.Resources.Requests.Storage().String())
		})
	}
}

func TestStorageAssessmentUsesExistingClaims(t *testing.T) {
	size := resource.MustParse("12288Mi")
	c := &api.OpenBaoCluster{Spec: api.OpenBaoClusterSpec{
		Storage:      api.StorageConfig{Size: "12Gi", StorageClassName: ptr.To("fast")},
		ReadReplicas: &api.ReadReplicaConfig{Replicas: 1, Storage: &api.ReadReplicaStorageConfig{Size: &size}},
	}}
	claim := func(reader bool, requested string) workloadsvc.DataClaim {
		return workloadsvc.DataClaim{Reader: reader, PVC: &corev1.PersistentVolumeClaim{
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("fast"), Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(requested)},
			}},
			Status: corev1.PersistentVolumeClaimStatus{Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
		}}
	}
	// The current PVC request is authoritative during expansion. The capacity
	// and the immutable template can still reflect the previous size.
	claims := []workloadsvc.DataClaim{claim(false, "12288Mi"), claim(true, "12Gi")}
	plan, err := planExpansions(c, claims)
	require.NoError(t, err)
	require.Empty(t, plan)
	claims[0] = claim(false, "10Gi")
	claims[1].PVC.Spec.StorageClassName = ptr.To("other")
	plan, err = planExpansions(c, claims)
	require.ErrorContains(t, err, "spec.storage.storageClassName")
	require.Empty(t, plan)
	c.Spec.ReadReplicas.Storage.StorageClassName = ptr.To("fast")
	_, err = planExpansions(c, claims)
	require.ErrorContains(t, err, "spec.readReplicas.storage.storageClassName")
	claims[1] = claim(true, "16Gi")
	_, err = planExpansions(c, claims)
	require.ErrorContains(t, err, "spec.readReplicas.storage.size")
	c.Spec.ReadReplicas.Storage.Size = nil
	_, err = planExpansions(c, claims)
	require.ErrorContains(t, err, "spec.storage.size")
	c.Spec.ReadReplicas.Replicas = 0
	plan, err = planExpansions(c, claims)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.Same(t, claims[0].PVC, plan[0].pvc)
	require.True(t, size.Equal(plan[0].size))
}
