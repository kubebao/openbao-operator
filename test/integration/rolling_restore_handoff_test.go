//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/restore"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
)

func TestFailedRollingUpgradeAllowsRestore(t *testing.T) {
	installRestoreExecutionPolicy(t)
	cluster := newMinimalClusterObj(newTestNamespace(t), "rolling-handoff")
	waitForOpenBaoRestoreAdmissionPolicies(t, cluster.Namespace)
	cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createRestoreVoterPool(t, cluster)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized, s.Phase, s.CurrentVersion = true, api.ClusterPhaseRunning, testPreviousOpenBaoVersion
		s.Upgrade = &api.UpgradeProgress{
			ExecutionID: "attempt", CurrentPartition: 3, FromVersion: s.CurrentVersion, TargetVersion: cluster.Spec.Version,
		}
	})
	controller := newControllerClient(t)
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	requireRollingUpgradeLock(t, controller, cluster)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Upgrade.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonStepDownFailed}
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: string(api.ConditionUpgrading), Status: metav1.ConditionFalse, Reason: upgrade.ReasonStepDownFailed, Message: "failed",
		})
	})
	reconcile := func() {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		manager := rolling.NewManager(controller, k8sScheme, nil, nil).WithReader(k8sClient)
		_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		require.NotNil(t, cluster.Status.Upgrade)
		require.NotNil(t, cluster.Status.Upgrade.Failure)
		require.Equal(t, upgrade.ReasonStepDownFailed, cluster.Status.Upgrade.Failure.Reason)
	}
	reconcile()
	require.Nil(t, cluster.Status.OperationLock)
	request := &api.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: cluster.Namespace},
		Spec: api.OpenBaoRestoreSpec{
			Cluster: cluster.Name, JWTAuthRole: "restore-role", Image: "openbao-backup:dev",
			Source: api.RestoreSource{AllowUnverifiedSnapshot: true, Key: "snapshot.snap", Target: api.BackupTarget{
				Bucket: testBackupBucket, Endpoint: "https://storage.example.com",
			}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, request))
	for range 4 {
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
		manager := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(k8sClient)
		_, err := manager.Reconcile(ctx, logr.Discard(), request)
		require.NoError(t, err)
	}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
	require.NotNil(t, request.Status.Execution)
	require.Equal(t, api.RestoreExecutionStageCreated, request.Status.Execution.Stage)
	reconcile()
	require.NotNil(t, cluster.Status.OperationLock)
	require.Equal(t, api.ClusterOperationRestore, cluster.Status.OperationLock.Operation)
}

func TestRollingCompletionResumesAfterRestoreReleasesLock(t *testing.T) {
	t.Parallel()
	cluster := newMinimalClusterObj(newTestNamespace(t), "completed-upgrade")
	require.NoError(t, k8sClient.Create(ctx, cluster))
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized, s.CurrentVersion = true, cluster.Spec.Version
	})
	controller := newControllerClient(t)
	mutate := adminopsstatus.NewMutator(k8sClient, controller)
	require.NoError(t, mutate(ctx, cluster, func(obj *api.OpenBaoCluster) error {
		now := metav1.Now()
		obj.Status.Upgrade = &api.UpgradeProgress{
			ExecutionID: "completing", CompletedPods: []int32{2, 1, 0}, CompletedAt: &now,
			FromVersion: testPreviousOpenBaoVersion, TargetVersion: obj.Status.CurrentVersion,
		}
		return nil
	}, adminops.RespectOwnership))
	requireRollingUpgradeLock(t, controller, cluster)
	// Exercise lock takeover and release without running a restore executor.
	lock := opslifecycle.OperationLock{Operation: api.ClusterOperationRestore, Holder: "restore"}
	require.NoError(t, opslifecycle.AcquireWithReader(ctx, k8sClient, controller, cluster, lock,
		opslifecycle.AcquireOptions{ForceIf: core.IsUpgradeOperationLockHeldByUs}))
	reconcile := func() error {
		t.Helper()
		key := client.ObjectKeyFromObject(cluster)
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		manager := rolling.NewManager(controller, k8sScheme, nil, nil).
			WithReader(k8sClient).WithAdminOpsStatusMutator(mutate)
		result, err := manager.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		if err == nil && cluster.Status.Upgrade != nil {
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		}
		return err
	}
	checkpoint := cluster.Status.Upgrade.DeepCopy()
	require.NoError(t, reconcile())
	require.True(t, lock.IsHeldBy(cluster.Status.OperationLock))
	require.Equal(t, checkpoint, cluster.Status.Upgrade)

	require.NoError(t, opslifecycle.ReleaseWithReader(ctx, k8sClient, controller, cluster, lock))
	// Pause while the controller forgets the completed upgrade. The patch
	// must conflict and keep the checkpoint.
	paused := false
	racing := interceptor.NewClient(controller, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if !paused {
				live := cluster.DeepCopy()
				live.Spec.Paused = true
				require.NoError(t, k8sClient.Update(ctx, live))
				paused = true
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	manager := rolling.NewManager(racing, k8sScheme, nil, nil).WithReader(k8sClient).
		WithAdminOpsStatusMutator(adminopsstatus.NewMutator(k8sClient, racing))
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.True(t, cluster.Spec.Paused)
	require.Nil(t, cluster.Status.OperationLock)
	require.Equal(t, checkpoint, cluster.Status.Upgrade)

	cluster.Spec.Paused = false
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.NoError(t, reconcile())
	require.Nil(t, cluster.Status.Upgrade)
	require.NoError(t, reconcile())
	require.Nil(t, cluster.Status.OperationLock)
}

func requireRollingUpgradeLock(t *testing.T, controller client.Client, cluster *api.OpenBaoCluster) {
	t.Helper()
	lock, err := core.AcquireUpgradeLockWithReaderIf(ctx, k8sClient, controller, logr.Discard(), cluster, "upgrade", nil)
	require.NoError(t, err)
	require.False(t, lock.Blocked)
}
