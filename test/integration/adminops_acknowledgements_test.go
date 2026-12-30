//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/bluegreen"
)

// Exercise both upgrade checkpoints and the status apply used by other
// operations. Ignore the separate patches used to acquire and renew locks.
func onAdminOpsWrite(t *testing.T, intercept func(write func() error) error) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			require.Equal(t, "status", sub)
			return intercept(func() error { return c.Status().Apply(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			write := func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) }
			options := (&client.SubResourcePatchOptions{}).ApplyOptions(opts)
			if options.FieldManager != constants.FieldOwnerAdminOpsStatus {
				return write()
			}
			require.Equal(t, "status", sub)
			return intercept(write)
		},
	}
}

// Interleave two writes to the same status field manager. The API server must
// reject the first write so the retry has to decide what is still current.
func conflictOnFirstAdminOpsWrite(t *testing.T, before func()) client.Client {
	t.Helper()
	first := true
	return interceptor.NewClient(newControllerClient(t), onAdminOpsWrite(t, func(write func() error) error {
		if !first {
			return write()
		}
		first = false
		before()
		err := write()
		require.True(t, apierrors.IsConflict(err), "first write returned %v", err)
		return err
	}))
}

func reconcileAdminOpsStatusPass(writer client.Client, observed *api.OpenBaoCluster) error {
	app := openbaocluster.NewOperationFactory(openbaocluster.RuntimeApplicationsConfig{Kubernetes: openbaocluster.RuntimeKubernetesConfig{
		Client: writer, APIReader: k8sClient, Scheme: k8sScheme,
	}})(nil)
	_, err := app.Reconcile(ctx, logr.Discard(), observed.DeepCopy(), openbaocluster.DefaultWorkloadResultPolicy(), nil)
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
	writer := conflictOnFirstAdminOpsWrite(t, func() {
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
	require.Empty(t, upgrade.PendingRequests(stored).Rollback)
	require.ErrorContains(t, err, "acknowledgement")
}

func startAdminOpsRollbackJob(
	t *testing.T,
	phase api.BlueGreenPhase,
	action bluegreen.ExecutorAction,
) (*api.OpenBaoCluster, *batchv1.Job) {
	t.Helper()
	cluster := newMinimalClusterObj(newTestNamespace(t), "rollback-failure")
	cluster.Spec.Upgrade = &api.UpgradeConfig{
		Strategy: api.UpdateStrategyBlueGreen, Image: "openbao-upgrade:dev", JWTAuthRole: "upgrade",
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, cluster.Namespace, cluster.Name)
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Initialized = true
		status.CurrentVersion = testPreviousOpenBaoVersion
		status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
		status.BlueGreen = &api.BlueGreenStatus{
			Phase: phase, OperationID: "bg-v2-rollback", BlueRevision: "blue", GreenRevision: "green",
			BlueReplicas: cluster.Spec.Replicas, GreenReplicas: cluster.Spec.Replicas,
			GreenImage: cluster.Spec.Image, GreenVersion: cluster.Spec.Version,
		}
	})
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	require.NoError(t, reconcileAdminOpsStatusPass(newControllerClient(t), cluster))
	job := findUpgradeJobByAction(t, cluster.Namespace, string(action))
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	return cluster, job
}

// A failed Job must leave a durable hold even if the Job expires before the next pass.
func requireRollbackFailureHold(
	t *testing.T,
	writer client.Client,
	cluster *api.OpenBaoCluster,
	job *batchv1.Job,
	reason api.BreakGlassReason,
) *api.OpenBaoCluster {
	t.Helper()
	job.Status.StartTime = job.CreationTimestamp.DeepCopy()
	job.Status.Failed = 1
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue},
		{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
	}
	require.NoError(t, k8sClient.Status().Update(ctx, job))
	require.NoError(t, reconcileAdminOpsStatusPass(writer, cluster))
	stored := &api.OpenBaoCluster{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	require.NotNil(t, stored.Status.BreakGlass)
	require.True(t, stored.Status.BreakGlass.Active)
	require.Equal(t, reason, stored.Status.BreakGlass.Reason)
	require.NotEmpty(t, stored.Status.BreakGlass.Nonce)
	// Simulate Job expiry and restart AdminOps without a hold acknowledgement.
	require.NoError(t, writer.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})))
	require.NoError(t, reconcileAdminOpsStatusPass(newControllerClient(t), stored))
	jobs := &batchv1.JobList{}
	require.NoError(t, k8sClient.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
	require.Empty(t, jobs.Items, "AdminOps must wait for the hold acknowledgement")
	return stored
}

func TestAdminOpsRecordsRollbackFailureDespiteIgnoredRequest(t *testing.T) {
	const newerRollback = "later-rollback"
	persist := adminopsstatus.NewMutator(k8sClient, k8sClient)
	for _, tt := range []struct {
		phase  api.BlueGreenPhase
		action bluegreen.ExecutorAction
		reason api.BreakGlassReason
	}{
		{api.PhaseRollingBack, bluegreen.ActionRepairConsensus, api.BreakGlassReasonRollbackConsensusRepairFailed},
		{api.PhaseRollbackCleanup, bluegreen.ActionRemoveGreenPeers, api.BreakGlassReasonRollbackCleanupPeerRemovalFailed},
	} {
		t.Run(string(tt.phase), func(t *testing.T) {
			cluster, job := startAdminOpsRollbackJob(t, tt.phase, tt.action)
			key := client.ObjectKeyFromObject(cluster)
			cluster.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Rollback: "rollback-request", Promote: "promote-request"}
			require.NoError(t, k8sClient.Update(ctx, cluster))

			// A second pass ignored a different request while the Job was running.
			// Commit its receipt just before the failure hold reaches the API server.
			writer := conflictOnFirstAdminOpsWrite(t, func() {
				latest := &api.OpenBaoCluster{}
				require.NoError(t, k8sClient.Get(ctx, key, latest))
				latest.Spec.Upgrade.Requests.Rollback = newerRollback
				require.NoError(t, k8sClient.Update(ctx, latest))
				require.NoError(t, persist(ctx, latest, func(obj *api.OpenBaoCluster) error {
					upgrade.MarkRollbackRequestHandled(&obj.Status, newerRollback)
					return nil
				}, adminops.RespectOwnership))
			})
			stored := requireRollbackFailureHold(t, writer, cluster, job, tt.reason)
			require.Equal(t, cluster.Status.BlueGreen, stored.Status.BlueGreen)
			require.NotNil(t, stored.Status.UpgradeRequests)
			require.Equal(t, newerRollback, stored.Status.UpgradeRequests.LastHandledRollback)
			require.Equal(t, cluster.Spec.Upgrade.Requests.Promote, stored.Status.UpgradeRequests.LastHandledPromote)
		})
	}
}

func TestAdminOpsRecordsRollbackFailureAfterInputRecovery(t *testing.T) {
	cluster, job := startAdminOpsRollbackJob(t, api.PhaseRollingBack, bluegreen.ActionRepairConsensus)
	expected := cluster.Status.BlueGreen.DeepCopy()
	// An older controller left the Job running without a recorded Blue replica count.
	blue := newScaleAdmissionStatefulSet(
		cluster.Namespace, portworkload.StableVoterStatefulSetName(cluster), map[string]string{"app": cluster.Name},
	)
	require.NoError(t, k8sClient.Create(ctx, blue))
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.BlueGreen.BlueReplicas = 0
	})
	key := client.ObjectKeyFromObject(cluster)
	observed := &api.OpenBaoCluster{}
	require.NoError(t, k8sClient.Get(ctx, key, observed))
	require.Zero(t, observed.Status.BlueGreen.BlueReplicas)

	// Both passes start with the same missing count. The first saves it while the
	// Job is running. The other recovers the same count and sees the Job fail.
	controller := newControllerClient(t)
	require.NoError(t, reconcileAdminOpsStatusPass(controller, observed.DeepCopy()))
	live := &api.OpenBaoCluster{}
	require.NoError(t, k8sClient.Get(ctx, key, live))
	require.Equal(t, expected, live.Status.BlueGreen)
	require.Nil(t, live.Status.BreakGlass)
	stored := requireRollbackFailureHold(t, controller, observed, job, api.BreakGlassReasonRollbackConsensusRepairFailed)
	require.Equal(t, expected, stored.Status.BlueGreen)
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
		writer := conflictOnFirstAdminOpsWrite(t, func() { setHold(t, cluster, "new") })
		require.NoError(t, openbaocluster.RecordOperationError(ctx, adminopsstatus.NewMutator(k8sClient, writer), original, desired, desired.Status.AdminOps.LastError))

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
		writer := conflictOnFirstAdminOpsWrite(t, func() { setHold(t, cluster, "second") })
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
