package openbaocluster

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	adminopsapp "github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminops"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Inject the change on the first direct cluster read after the workload
// invocation. The cached object stays unchanged.
func TestLifecycleRechecksRequestBeforeOperations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      func(*api.OpenBaoCluster)
		wantCalls int
	}{
		{"repair waiting", func(*api.OpenBaoCluster) {}, 1},
		{"pause", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }, 0},
		{"replacement", func(c *api.OpenBaoCluster) { c.UID = "another" }, 0},
		{"edit", func(c *api.OpenBaoCluster) { c.Generation++ }, 0},
		{"deletion", func(c *api.OpenBaoCluster) { now := metav1.Now(); c.DeletionTimestamp = &now }, 0},
		{"hold", func(c *api.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "hold"}
		}, 0},
		{"lost finalizer", func(c *api.OpenBaoCluster) { c.Finalizers = nil }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newOpenBaoClusterTestScheme(t)
			cluster := migrationHoldCluster()
			cluster.UID = "original"
			cluster.Status.Workload = &api.WorkloadControllerStatus{}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.OpenBaoCluster{}).WithObjects(cluster).Build()
			calls := 0
			next := adminopsapp.NewApplication(adminopsapp.Dependencies{Client: c, APIReader: c, Scheme: scheme},
				func(context.Context, logr.Logger, *api.OpenBaoCluster, *api.OpenBaoCluster, upgrade.RequestAcknowledgements, string) error {
					calls++
					return nil
				}, nil)
			live := interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := base.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				tc.edit(obj.(*api.OpenBaoCluster))
				return nil
			}})
			parent := &OpenBaoClusterReconciler{Client: c, ControllerRuntime: ControllerRuntime{SingleTenantMode: true, APIReader: live},
				Applications: app.NewApplications(app.ApplicationsConfig{
					Client: c, APIReader: c, AdminOpsApplication: next, WorkloadPolicy: app.DefaultWorkloadResultPolicy(),
					WorkloadReconcilers: []app.SubReconciler{workloadSubReconcilerStub{delay: time.Second}},
				})}
			r := &lifecycleReconciler{parent: parent}
			result, err := r.reconcileCluster(t.Context(), logr.Discard(), cluster, nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantCalls, calls)
			require.Equal(t, ctrl.Result{RequeueAfter: time.Second}, result)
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
