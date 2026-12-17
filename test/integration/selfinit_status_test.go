//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
)

func TestWorkloadInitializationConflict(t *testing.T) {
	// Create both legacy clusters before installing the admission policy.
	// New clusters must use Target, which requires self-init.
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	base, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ns := createNamespace(t, ctx, c)
	native := newMinimalClusterObj(ns, "native")
	native.Spec.ControllerJWTMode = api.ControllerJWTModeShared
	manual := native.DeepCopy()
	manual.Name = "manual"
	manual.Spec.SelfInit = nil
	require.NoError(t, c.Create(ctx, native))
	require.NoError(t, c.Create(ctx, manual))
	installControllerJWTAdmission(t, c, ns)

	for _, observed := range []*api.OpenBaoCluster{native, manual} {
		t.Run(observed.Name, func(t *testing.T) {
			selfInit := observed.Spec.SelfInit != nil
			confirmed := observed.DeepCopy()
			confirmed.Status.Initialized = true
			confirmed.Status.SelfInitialized = selfInit
			confirmed.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "stale"}

			edited := observed.DeepCopy()
			if selfInit {
				edited.Spec.SelfInit = nil
			} else {
				edited.Spec.Paused = true
			}
			require.NoError(t, c.Update(ctx, edited))
			require.NotEqual(t, observed.Generation, edited.Generation)
			current := edited.DeepCopy()
			current.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "live"}
			patch := func(before, after *api.OpenBaoCluster) {
				t.Helper()
				require.NoError(t, app.PatchWorkloadOwnedFields(ctx, c, c, logr.Discard(), before, after, "test"))
			}
			assertInitialized := func(revision string) {
				t.Helper()
				var got api.OpenBaoCluster
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(edited), &got))
				require.True(t, got.Status.Initialized)
				require.Equal(t, selfInit, got.Status.SelfInitialized)
				require.NotNil(t, got.Status.Workload)
				require.Equal(t, revision, got.Status.Workload.PolicyRevision)
			}
			patch(edited, current)
			// Observe the policy update before the competing confirmation.
			// The next pass may then update progress if only the flags change.
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(edited), edited))

			// The first apply conflicts with the edit. The confirmation must
			// survive a temporary failure of the subsequent direct read.
			reads := 0
			reader := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption,
				) error {
					reads++
					if reads == 1 {
						return apierrors.NewServiceUnavailable("temporary refresh failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			require.NoError(t, app.PatchWorkloadOwnedFields(ctx, reader, c, logr.Discard(), observed, confirmed, "test"))
			require.Equal(t, 2, reads)
			assertInitialized("live")

			// A pass started after the edit but before confirmation must not
			// clear the flags by omitting them from the same manager's apply.
			current.Status.Workload.PolicyRevision = "later"
			patch(edited, current)
			assertInitialized("later")

			// A later spec can retire input even on a cluster initialized by
			// the operator. A stale pass must not change the recorded mode.
			competing := confirmed.DeepCopy()
			competing.Status.SelfInitialized = !selfInit
			patch(observed, competing)
			assertInitialized("later")
			patch(edited, competing)
			assertInitialized("later")
		})
	}
}

func TestWorkloadConfirmationRequiresSameCluster(t *testing.T) {
	before := createMinimalCluster(t, newTestNamespace(t), "first")
	confirmed := before.DeepCopy()
	confirmed.Status.Initialized, confirmed.Status.SelfInitialized = true, true
	require.NoError(t, k8sClient.Delete(ctx, before.DeepCopy(), client.Preconditions{UID: &before.UID}))
	next := createMinimalCluster(t, before.Namespace, before.Name)
	require.NotEqual(t, before.UID, next.UID)
	err := app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, confirmed, "test")
	require.ErrorContains(t, err, "cluster UID changed")
	var stored api.OpenBaoCluster
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(next), &stored))
	require.False(t, stored.Status.Initialized || stored.Status.SelfInitialized)
}

func TestWorkloadProgressConflict(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		name := "stale-error"
		if confirm {
			name = "new-confirmation"
		}
		t.Run(name, func(t *testing.T) {
			before := createMinimalCluster(t, newTestNamespace(t), name)
			live := before.DeepCopy()
			live.Status.Initialized = !confirm
			live.Status.Workload = &api.WorkloadControllerStatus{
				PolicyRevision: "verified",
				PolicyReconciliation: &api.PolicyReconciliationStatus{
					Revisions: map[string]string{"backup": "verified"},
				},
			}
			patch := func(next *api.OpenBaoCluster) error {
				return app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, next, "test")
			}
			require.NoError(t, patch(live))

			// A stale pass skips policy reconciliation. Only its new
			// initialization confirmation can survive the conflict.
			stale := before.DeepCopy()
			stale.Status.Initialized = confirm
			stale.Status.SelfInitialized = confirm
			stale.Status.Workload = &api.WorkloadControllerStatus{
				LastError: &api.ControllerErrorStatus{Reason: "InfrastructureError"},
			}
			err := patch(stale)
			var stored api.OpenBaoCluster
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(before), &stored))
			require.Equal(t, before.Generation, stored.Generation)
			require.True(t, stored.Status.Initialized)
			require.Equal(t, confirm, stored.Status.SelfInitialized)
			require.Equal(t, live.Status.Workload, stored.Status.Workload)
			if confirm {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "workload status changed")
			}
		})
	}
}

// A stale pass can compute the same progress as the previous reconcile.
// Repeating that result must succeed without clearing initialization.
func TestWorkloadProgressReplay(t *testing.T) {
	before := createMinimalCluster(t, newTestNamespace(t), "progress-replay")
	live := before.DeepCopy()
	live.Status.Initialized = true
	live.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "verified"}
	patch := func(next *api.OpenBaoCluster) error {
		return app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, next, "test")
	}
	require.NoError(t, patch(live))
	replay := before.DeepCopy()
	replay.Status.Workload = live.Status.Workload.DeepCopy()
	require.NoError(t, patch(replay))
	var stored api.OpenBaoCluster
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(before), &stored))
	require.True(t, stored.Status.Initialized)
	require.Equal(t, live.Status.Workload, stored.Status.Workload)
}
