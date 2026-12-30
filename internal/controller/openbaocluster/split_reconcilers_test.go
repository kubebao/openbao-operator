package openbaocluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestLifecycleReconcilerReconcile_UsesAPIReaderWhenAvailable(t *testing.T) {
	t.Parallel()

	scheme := newOpenBaoClusterTestScheme(t)
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "lifecycle-api-reader", Namespace: "default", UID: "live-cluster",
			Generation: 3, ResourceVersion: "8", Finalizers: []string{api.OpenBaoClusterFinalizer},
		},
		Spec: api.OpenBaoClusterSpec{Paused: true, Profile: api.ProfileDevelopment},
	}
	key := client.ObjectKeyFromObject(cluster)
	stale := cluster.DeepCopy()
	stale.Generation--
	stale.ResourceVersion = "7"
	stale.Spec.Paused = false

	for _, tc := range []struct {
		name    string
		cached  *api.OpenBaoCluster
		readErr error
	}{
		{name: "cache miss"},
		{name: "stale active cluster", cached: stale},
		{name: "live read failed", cached: stale, readErr: errors.New("initial live read failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cachedReads, liveReads []client.ObjectKey
			cache := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster)
			if tc.cached != nil {
				cache.WithObjects(tc.cached.DeepCopy())
			}
			cachedClient := cache.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					cachedReads = append(cachedReads, k)
					return c.Get(ctx, k, obj, opts...)
				},
			}).Build()
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						liveReads = append(liveReads, k)
						require.IsType(t, cluster, obj)
						if tc.readErr != nil {
							return tc.readErr
						}
						require.NoError(t, c.Get(ctx, k, obj, opts...))
						require.Equal(t, cluster.UID, obj.GetUID())
						return nil
					},
				}).Build()
			r := &lifecycleReconciler{parent: &OpenBaoClusterReconciler{
				Client:            cachedClient,
				ControllerRuntime: ControllerRuntime{SingleTenantMode: true, APIReader: live},
			}}
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.Equal(t, []client.ObjectKey{key}, liveReads, "initial APIReader.Get")
			require.Empty(t, cachedReads, "Lifecycle must not consult the cache")
			require.Zero(t, result)
			if tc.readErr != nil {
				require.ErrorIs(t, err, tc.readErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestHealthNeverFinalizes(t *testing.T) {
	cluster := migrationHoldCluster()
	cluster.UID = "retiring"
	cluster.Spec.Paused = true
	now := metav1.Now()
	cluster.DeletionTimestamp = &now
	scheme := newOpenBaoClusterTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	key := client.ObjectKeyFromObject(cluster)
	var before, after api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), key, &before))
	r := &healthReconciler{parent: &OpenBaoClusterReconciler{Client: c, ControllerRuntime: ControllerRuntime{SingleTenantMode: true}}}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result)
	require.NoError(t, c.Get(t.Context(), key, &after))
	require.Equal(t, before.ResourceVersion, after.ResourceVersion)
	require.Contains(t, after.Finalizers, api.OpenBaoClusterFinalizer)
}
