package openbaocluster

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type changeDuringRepair func()

func (change changeDuringRepair) Reconcile(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
	change()
	return recon.Result{}, nil
}

func TestLifecycleRechecksDependenciesAfterRepair(t *testing.T) {
	for _, test := range []string{"tenant", "admission"} {
		t.Run(test, func(t *testing.T) {
			cluster, tracker, parent := newAdmissionRuntimeTestContext(t)
			k := parent.Client
			tracker.Set(admission.Status{OverallReady: true, CheckedAt: time.Now()})
			var change changeDuringRepair = func() {
				// The dependency tracker must refresh even if its cache is ready.
				require.True(t, tracker.Current().OverallReady)
			}
			if test == "tenant" {
				parent.AdmissionTracker = nil
				change = func() {
					require.NoError(t, k.Delete(t.Context(), &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: constants.TenantRoleBindingName, Namespace: cluster.Namespace}}))
				}
			}
			repaired := false
			calls := 0
			next := &app.Operations{Upgrade: func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
				calls++
				return recon.Result{}, nil
			}}
			parent.Applications = app.NewApplications(app.ApplicationsConfig{Client: k, APIReader: k, Operations: next, WorkloadPolicy: app.DefaultWorkloadResultPolicy(), WorkloadReconcilers: []app.SubReconciler{changeDuringRepair(func() { change(); repaired = true })}})
			r := &lifecycleReconciler{parent: parent}
			result, err := r.reconcileCluster(t.Context(), logr.Discard(), cluster, nil)
			require.True(t, repaired)
			require.NoError(t, err)
			require.Zero(t, calls)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		})
	}
}

// Feed real reservation writes back through the filter used by the Lifecycle
// queue. Limit the number of immediate passes so a regression cannot spin.
func TestPendingUpgradeRespectsRetryDelay(t *testing.T) {
	scheme := newOpenBaoClusterTestScheme(t)
	cluster := settledCluster()
	cluster.UID = "current"
	cluster.Spec.Version = "2.6.5"
	cluster.Spec.Replicas = 3
	cluster.Status.ReadyReplicas = 2
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, UID: "pool"}}
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Spec.Replicas = ptr.To(int32(3))
	sts.Status.ReadyReplicas = 2
	sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = "serving", "frozen"
	next := &portworkload.UpgradeCandidate{Voters: sts, VoterTarget: "candidate", PublishVoters: func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
		t.Fatal("cannot republish before all voters are ready")
		return recon.Result{}, nil
	}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sts).WithStatusSubresource(cluster).Build()
	key := client.ObjectKeyFromObject(cluster)
	read := func() *api.OpenBaoCluster {
		live := &api.OpenBaoCluster{}
		require.NoError(t, k.Get(t.Context(), key, live))
		return live
	}
	filter := lifecyclePredicate()
	writes, passes := 0, 0
	queued := true
	watched := interceptor.NewClient(k, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, base client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		before := read()
		if err := base.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		after := read()
		if !before.Status.OperationLock.SameReservation(after.Status.OperationLock) {
			writes++
		}
		if filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
			queued = true
		}
		return nil
	}})
	ops := app.NewOperationFactory(app.RuntimeApplicationsConfig{Kubernetes: app.RuntimeKubernetesConfig{Client: watched, APIReader: k, Scheme: scheme}})(next)
	for queued && passes < 3 {
		passes++
		queued = false
		result, err := ops.Reconcile(t.Context(), logr.Discard(), read(), app.DefaultWorkloadResultPolicy(), nil)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
	}
	require.Nil(t, read().Status.OperationLock)
	require.Equal(t, 1, passes)
	require.Zero(t, writes, "unready voters cannot take the upgrade lock")
	released := read()
	held := released.DeepCopy()
	held.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore", RequestUID: "external"}
	require.True(t, filter.Update(event.UpdateEvent{ObjectOld: held, ObjectNew: released}))
}
