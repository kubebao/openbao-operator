package openbaocluster

import (
	"context"
	"errors"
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
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

type workloadSubReconcilerStub struct {
	delay time.Duration
	err   error
	calls int
}

func (s *workloadSubReconcilerStub) Reconcile(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
	s.calls++
	return recon.Result{RequeueAfter: s.delay}, s.err
}

// Inject the change on the first direct cluster read after the workload
// invocation. The cached object stays unchanged.
func TestLifecycleRechecksRequestBeforeOperations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      func(*api.OpenBaoCluster)
		readErr   error
		wantCalls int
	}{
		{name: "repair waiting", wantCalls: 1},
		{name: "pause", edit: func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
		{name: "replacement", edit: func(c *api.OpenBaoCluster) { c.UID = "another" }},
		{name: "edit", edit: func(c *api.OpenBaoCluster) { c.Generation++ }},
		{name: "deletion", edit: func(c *api.OpenBaoCluster) { now := metav1.Now(); c.DeletionTimestamp = &now }},
		{name: "hold", edit: func(c *api.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "hold"}
		}},
		{name: "lost finalizer", edit: func(c *api.OpenBaoCluster) { c.Finalizers = nil }},
		{name: "read failed", readErr: errors.New("live read failed after workload repair")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newOpenBaoClusterTestScheme(t)
			cluster := migrationHoldCluster()
			cluster.UID = "original"
			cluster.Status.Workload = &api.WorkloadControllerStatus{}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).Build()
			workload := &workloadSubReconcilerStub{delay: time.Second}
			calls, reads := 0, 0
			next := &app.Operations{Upgrade: func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
				calls++
				return recon.Result{}, nil
			}}
			live := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					require.Equal(t, 1, workload.calls, "read must follow repair")
					require.Equal(t, client.ObjectKeyFromObject(cluster), key)
					require.IsType(t, cluster, obj)
					if tc.readErr != nil {
						return tc.readErr
					}
					if err := base.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if tc.edit != nil {
						tc.edit(obj.(*api.OpenBaoCluster))
					}
					return nil
				},
			})
			parent := &OpenBaoClusterReconciler{
				Client:            c,
				ControllerRuntime: ControllerRuntime{SingleTenantMode: true, APIReader: live},
				Applications: app.NewApplications(app.ApplicationsConfig{
					Client: c, APIReader: c, Operations: next, WorkloadPolicy: app.DefaultWorkloadResultPolicy(),
					WorkloadReconcilers: []app.SubReconciler{workload},
				}),
			}
			r := &lifecycleReconciler{parent: parent}
			result, err := r.reconcileCluster(t.Context(), logr.Discard(), cluster, nil)
			require.Equal(t, tc.wantCalls, calls, "operation calls")
			require.Equal(t, 1, reads, "direct cluster reads after repair")
			if tc.readErr != nil {
				require.ErrorIs(t, err, tc.readErr)
				require.Zero(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{RequeueAfter: time.Second}, result)
		})
	}
}

func TestLifecycleReconciler_SteadyStateRequeue(t *testing.T) {
	permanentErr := operatorerrors.WithReason(
		constants.ReasonImageVersionMismatch,
		operatorerrors.WrapPermanentConfig(errors.New("image version does not match spec.version")),
	)
	tests := []struct {
		name         string
		reconcilers  []app.SubReconciler
		wantDelay    time.Duration
		enabled      bool
		singleTenant bool
		policyDelay  time.Duration
		wantReason   string
	}{
		{
			name:      "successful steady state requeues",
			wantDelay: constants.RequeueStandard,
		},
		{
			name:         "single tenant without policy repair requeues",
			singleTenant: true,
			wantDelay:    constants.RequeueStandard,
		},
		{
			name:        "handled permanent error does not requeue",
			reconcilers: []app.SubReconciler{&workloadSubReconcilerStub{err: permanentErr}},
			wantReason:  constants.ReasonImageVersionMismatch,
		},
		{name: "policy interval preserves multi-tenant poll", enabled: true, policyDelay: 5 * time.Minute, wantDelay: constants.RequeueStandard},
		{name: "policy interval preserves earlier workload retry", enabled: true, policyDelay: 5 * time.Minute,
			reconcilers: []app.SubReconciler{&workloadSubReconcilerStub{delay: time.Second}}, wantDelay: time.Second},
		{name: "single tenant uses policy interval", enabled: true, singleTenant: true, policyDelay: 5 * time.Minute, wantDelay: 5 * time.Minute},
		{name: "feature disabled preserves explicit retry", reconcilers: []app.SubReconciler{&workloadSubReconcilerStub{delay: 5 * time.Minute}}, wantDelay: 5 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newOpenBaoClusterTestScheme(t)
			cluster := &api.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "multi-tenant-workload",
					Namespace:       "default",
					ResourceVersion: "1",
				},
			}
			cluster.Spec.ReconcilePolicies = tt.enabled
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&api.OpenBaoCluster{}).
				WithObjects(cluster.DeepCopy()).
				Build()
			parent := &OpenBaoClusterReconciler{
				Client:            fakeClient,
				ControllerRuntime: ControllerRuntime{SingleTenantMode: tt.singleTenant},
				Applications: app.NewApplications(app.ApplicationsConfig{
					Client:              fakeClient,
					WorkloadReconcilers: tt.reconcilers,
					PolicyReconciler:    &workloadSubReconcilerStub{delay: tt.policyDelay},
					WorkloadPolicy:      app.DefaultWorkloadResultPolicy(),
				}),
			}

			result, err := (&lifecycleReconciler{parent: parent}).reconcileWorkload(
				t.Context(),
				logr.Discard(),
				cluster, parent.Applications.StartPass(),
				func(error) {},
			)
			require.NoError(t, err)
			require.Equal(t, tt.wantDelay, result.RequeueAfter)
			require.NotNil(t, cluster.Status.Workload)
			lastError := cluster.Status.Workload.LastError
			if tt.wantReason == "" {
				require.Nil(t, lastError)
			} else {
				require.NotNil(t, lastError)
				require.Equal(t, tt.wantReason, lastError.Reason)
			}
		})
	}
}
