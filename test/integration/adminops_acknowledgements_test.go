//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Interleave two writes to the same status field manager. The API server must
// reject the first apply so the retry has to decide what is still current.
func conflictOnFirstAdminOpsApply(t *testing.T, before func()) client.Client {
	t.Helper()
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	first := true
	return interceptor.NewClient(base, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string,
			obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption,
		) error {
			if !first {
				return c.SubResource(sub).Apply(ctx, obj, opts...)
			}
			first = false
			require.Equal(t, "status", sub)
			before()
			err := c.Status().Apply(ctx, obj, opts...)
			require.True(t, apierrors.IsConflict(err), "first apply returned %v", err)
			return err
		},
	})
}

func reconcileAdminOpsStatusPass(writer client.Client, observed *api.OpenBaoCluster) error {
	app := openbaocluster.NewAdminOpsApplication(openbaocluster.AdminOpsDependencies{
		Client: writer, APIReader: k8sClient, Scheme: k8sScheme,
	})
	_, err := app.Reconcile(ctx, logr.Discard(), observed, observed.DeepCopy(), nil)
	return err
}

func TestAdminOpsPreservesNewerRollbackAcknowledgement(t *testing.T) {
	// Both passes ignore rollback on an idle cluster. The BlueGreen state
	// stays the same, so only the request receipt distinguishes the passes.
	cluster := newMinimalClusterObj(newTestNamespace(t), "rollback-receipt")
	cluster.Spec.Upgrade = &api.UpgradeConfig{
		Strategy: api.UpdateStrategyBlueGreen,
		Requests: &api.UpgradeRequestConfig{Rollback: "first"},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	persist := adminopsstatus.NewMutator(k8sClient, k8sClient)
	require.NoError(t, persist(ctx, cluster, func(obj *api.OpenBaoCluster) error {
		obj.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
		obj.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle}
		return nil
	}, adminops.RespectOwnership))
	writer := conflictOnFirstAdminOpsApply(t, func() {
		next := cluster.DeepCopy()
		next.Spec.Upgrade.Requests.Rollback = "second"
		require.NoError(t, k8sClient.Update(ctx, next))
		require.NoError(t, reconcileAdminOpsStatusPass(k8sClient, next))
	})
	err := reconcileAdminOpsStatusPass(writer, cluster)
	stored := &api.OpenBaoCluster{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	require.Equal(t, "second", stored.Spec.Upgrade.Requests.Rollback)
	require.Equal(t, cluster.Status.BlueGreen, stored.Status.BlueGreen)
	require.NotNil(t, stored.Status.UpgradeRequests)
	require.Equal(t, "second", stored.Status.UpgradeRequests.LastHandledRollback)
	require.False(t, upgrade.RollbackRequestPending(stored))
	require.ErrorContains(t, err, "acknowledgement")
}

func TestAdminOpsPreservesNewerRecoveryHold(t *testing.T) {
	persist := adminopsstatus.NewMutator(k8sClient, k8sClient)
	setHold := func(t *testing.T, cluster *api.OpenBaoCluster, nonce string) {
		t.Helper()
		require.NoError(t, persist(ctx, cluster, func(obj *api.OpenBaoCluster) error {
			obj.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			obj.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseRollingBack, OperationID: "rollback"}
			obj.Status.BreakGlass = &api.BreakGlassStatus{
				Active: true, Nonce: nonce, Reason: api.BreakGlassReasonRollbackConsensusRepairFailed,
			}
			return nil
		}, adminops.RespectOwnership))
	}

	t.Run("record error", func(t *testing.T) {
		cluster := createMinimalCluster(t, newTestNamespace(t), "admin-error")
		original := cluster.DeepCopy()
		desired := cluster.DeepCopy()
		desired.Status.AdminOps = &api.AdminOpsControllerStatus{LastError: &api.ControllerErrorStatus{Reason: "TestError"}}
		writer := conflictOnFirstAdminOpsApply(t, func() { setHold(t, cluster, "new") })
		require.NoError(t, openbaocluster.PatchAdminOpsOwnedFieldsWithReader(ctx, k8sClient, writer, logr.Discard(),
			original, desired, upgrade.RequestAcknowledgements{}, "adminops-error"))

		stored := &api.OpenBaoCluster{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
		require.NotNil(t, cluster.Status.BreakGlass)
		require.Equal(t, cluster.Status.BreakGlass, stored.Status.BreakGlass)
		require.Equal(t, cluster.Status.BlueGreen, stored.Status.BlueGreen)
		require.Equal(t, "TestError", stored.Status.AdminOps.LastError.Reason)
	})

	t.Run("acknowledge hold", func(t *testing.T) {
		cluster := newMinimalClusterObj(newTestNamespace(t), "recovery-hold")
		cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
		cluster.Spec.BreakGlassAck = "first"
		require.NoError(t, k8sClient.Create(ctx, cluster))
		setHold(t, cluster, "first")
		writer := conflictOnFirstAdminOpsApply(t, func() { setHold(t, cluster, "second") })
		err := reconcileAdminOpsStatusPass(writer, cluster.DeepCopy())
		stored := &api.OpenBaoCluster{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
		require.True(t, stored.Status.BreakGlass.Active)
		require.Equal(t, "second", stored.Status.BreakGlass.Nonce)
		require.Zero(t, stored.Status.BlueGreen.RollbackAttempt)
		require.ErrorContains(t, err, "recovery hold")

		stored.Spec.BreakGlassAck = "second"
		require.NoError(t, k8sClient.Update(ctx, stored))
		require.NoError(t, reconcileAdminOpsStatusPass(k8sClient, stored))
		current := &api.OpenBaoCluster{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), current))
		require.False(t, current.Status.BreakGlass.Active)
		require.NotNil(t, current.Status.BreakGlass.AcknowledgedAt)
		require.EqualValues(t, 1, current.Status.BlueGreen.RollbackAttempt)
	})
}
