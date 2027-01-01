package openbaocluster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/simulation"
)

func TestStorageExpansionSupersessionSimulation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		commit bool
	}{
		{"first expansion rejected", false},
		{"reply lost after first expansion", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: api.OpenBaoClusterSpec{
					Replicas: 1, Storage: api.StorageConfig{Size: "10Gi"},
					ReadReplicas: &api.ReadReplicaConfig{Replicas: 2, Storage: &api.ReadReplicaStorageConfig{
						Size: quantityPtr(resource.MustParse("20Gi")),
					}},
				},
			}
			claim := func(name string) *corev1.PersistentVolumeClaim {
				pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: cluster.Namespace, UID: types.UID(name + "-uid"),
					Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name},
				}}
				markStorageTestPVC(cluster, pvc)
				pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}
				pvc.Status.Capacity = pvc.Spec.Resources.Requests.DeepCopy()
				return pvc
			}
			voter := claim("data-test-0")
			reader0, reader1 := claim("data-test-read-0"), claim("data-test-read-1")
			var attempts []string
			interrupt := true
			c := fake.NewClientBuilder().WithObjects(voter, reader0, reader1).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
					p client.Patch, opts ...client.PatchOption) error {
					pvc := obj.(*corev1.PersistentVolumeClaim)
					attempts = append(attempts, pvc.Spec.Resources.Requests.Storage().String())
					if !interrupt {
						return c.Patch(ctx, obj, p, opts...)
					}
					require.Contains(t, []string{reader0.Name, reader1.Name}, pvc.Name)
					if !tc.commit {
						return apierrors.NewServiceUnavailable("write rejected")
					}
					require.NoError(t, c.Patch(ctx, pvc.DeepCopy(), p, opts...))
					return simulation.ErrResponseLost
				},
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
					t.Fatalf("unexpected delete of %s", obj.GetName())
					return nil
				},
			}).Build()
			requests := func() []string {
				t.Helper()
				sizes := make([]string, 0, 3)
				for _, original := range []*corev1.PersistentVolumeClaim{voter, reader0, reader1} {
					var got corev1.PersistentVolumeClaim
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(original), &got))
					require.Equal(t, original.UID, got.UID, original.Name)
					sizes = append(sizes, got.Spec.Resources.Requests.Storage().String())
				}
				return sizes
			}
			deps := StorageDependencies{Resources: StorageResourceRuntime{Client: c}}
			_, err := NewStorageReconciler(deps).Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy())
			require.Error(t, err)
			require.Equal(t, []string{"20Gi"}, attempts)
			partial := requests()

			// After restart the readers inherit 15Gi. Only a committed reader request
			// makes this a shrink, even though capacity still reports 10Gi.
			interrupt, attempts = false, nil
			cluster.Spec.ReadReplicas.Storage = nil
			cluster.Spec.Storage.Size = "15Gi"
			restarted := NewStorageReconciler(deps)
			_, err = restarted.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy())
			if tc.commit {
				require.ElementsMatch(t, []string{"10Gi", "10Gi", "20Gi"}, partial)
				require.Error(t, err)
				require.Empty(t, attempts, "a shrink blocks expansion in both pools")
				require.Equal(t, partial, requests())
			} else {
				require.Equal(t, []string{"10Gi", "10Gi", "10Gi"}, partial)
				require.NoError(t, err)
				require.Equal(t, []string{"15Gi", "15Gi", "15Gi"}, attempts)
				require.Equal(t, attempts, requests())
			}

			attempts = nil
			cluster.Spec.Storage.Size = "25Gi"
			_, err = restarted.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy())
			require.NoError(t, err)
			require.Equal(t, []string{"25Gi", "25Gi", "25Gi"}, attempts)
			require.Equal(t, attempts, requests())
		})
	}
}
