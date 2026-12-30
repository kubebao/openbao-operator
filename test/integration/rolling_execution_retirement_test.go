//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/restore"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestRollingRetryWaitsForForegroundExecutorRetirement(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	cluster, controller := f.cluster, f.operator
	cluster.Spec.Upgrade = &api.UpgradeConfig{
		JWTAuthRole: "upgrade", Image: "upgrade:test", Requests: &api.UpgradeRequestConfig{Retry: "retry-now"},
	}
	f.updateVersion(t, scaleDownTargetVersion)
	sts := f.reconcile(t)
	guard := workload.NewManager(controller, k8sScheme, "").WithRaftMembershipReader(f.raft)
	mutate := adminopsstatus.NewMutator(controller, controller)
	require.NoError(t, mutate(ctx, cluster, func(obj *api.OpenBaoCluster) error {
		obj.Status.Upgrade = &api.UpgradeProgress{
			ExecutionID: "old-execution", CurrentPartition: 3,
			FromVersion: obj.Status.CurrentVersion, TargetVersion: obj.Spec.Version,
			Failure: &api.ControllerErrorStatus{Reason: upgrade.ReasonStepDownTimeout},
		}
		return nil
	}, adminops.RespectOwnership))
	job, pod := createActiveStepDown(t, controller, cluster)
	newManager := func() *rolling.Manager {
		return rolling.NewManager(controller, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").WithVoterRolloutGuard(guard).
			WithAdminOpsStatusMutator(mutate)
	}
	_, err := newManager().Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.NotNil(t, job.DeletionTimestamp)
	require.Contains(t, job.Finalizers, metav1.FinalizerDeleteDependents)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, "old-execution", cluster.Status.Upgrade.ExecutionID)
	require.NotNil(t, cluster.Status.Upgrade.Failure)
	require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)

	require.NoError(t, controller.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	finishStepDownDeletion(t, controller, job, pod)
	_, err = newManager().Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, controller.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, "old-execution", cluster.Status.Upgrade.ExecutionID)
	require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)

	// Kubernetes observes the hold and all replacements. Only then can
	// the retry complete, after two fresh Raft observations.
	reportVoterRollout(t, f.original, sts, 0, cluster.Spec.Version)
	_, err = newManager().Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorContains(t, err, "awaiting a fresh Autopilot observation")
	f.raft.index++
	_, err = newManager().Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientClusterState)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NotEmpty(t, cluster.Status.Upgrade.ExecutionID)
	require.NotEqual(t, "old-execution", cluster.Status.Upgrade.ExecutionID)
	require.Nil(t, cluster.Status.Upgrade.Failure)
	require.Empty(t, upgrade.PendingRequests(cluster).Retry)
	accepted := cluster.Status.Upgrade.ExecutionID
	_, err = newManager().Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientClusterState)
	require.Equal(t, accepted, cluster.Status.Upgrade.ExecutionID)
}

func TestFailedRollingUpgradeHoldsRestoreUntilStepDownRetires(t *testing.T) {
	installRestoreExecutionPolicy(t)
	for _, tc := range []struct {
		reason    string
		partition int32
		completed []int32
	}{
		{upgrade.ReasonStepDownTimeout, 3, nil},
		{upgrade.ReasonPodNotReady, 2, []int32{2}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			cluster := newMinimalClusterObj(newTestNamespace(t), "rolling-handoff")
			waitForOpenBaoRestoreAdmissionPolicies(t, cluster.Namespace)
			cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
			cluster.Spec.Upgrade = &api.UpgradeConfig{JWTAuthRole: "upgrade", Image: "upgrade:test"}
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
			job, pod := createActiveStepDown(t, controller, cluster)
			updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
				s.Upgrade.CurrentPartition, s.Upgrade.CompletedPods = tc.partition, tc.completed
				s.Upgrade.Failure = &api.ControllerErrorStatus{Reason: tc.reason}
				meta.SetStatusCondition(&s.Conditions, metav1.Condition{
					Type: string(api.ConditionUpgrading), Status: metav1.ConditionFalse, Reason: tc.reason, Message: "failed",
				})
			})
			reconcile := func() {
				t.Helper()
				require.NoError(t, k8sClient.Get(ctx, key, cluster))
				manager := rolling.NewManager(controller, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").WithReader(k8sClient)
				_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
				require.NoError(t, err)
				require.NoError(t, k8sClient.Get(ctx, key, cluster))
				require.NotNil(t, cluster.Status.Upgrade)
				require.NotNil(t, cluster.Status.Upgrade.Failure)
				require.Equal(t, tc.reason, cluster.Status.Upgrade.Failure.Reason)
			}
			reconcile()
			request := &api.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: cluster.Namespace},
				Spec: api.OpenBaoRestoreSpec{
					Cluster: cluster.Name, JWTAuthRole: "restore-role", Image: "openbao-backup:dev",
					Source: api.RestoreSource{Key: "snapshot.snap", Target: api.BackupTarget{
						Bucket: testBackupBucket, Endpoint: "https://storage.example.com",
					}},
				},
			}
			require.NoError(t, k8sClient.Create(ctx, request))
			runRestore := func() {
				t.Helper()
				for range 3 {
					require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
					manager := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(k8sClient)
					_, err := manager.Reconcile(ctx, logr.Discard(), request)
					require.NoError(t, err)
				}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
			}
			runRestore()
			require.Equal(t, api.RestorePhaseValidating, request.Status.Phase)
			reconcile()
			require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
			jobs := &batchv1.JobList{}
			require.NoError(t, k8sClient.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 1)
			require.Equal(t, job.UID, jobs.Items[0].UID)
			finishStepDownDeletion(t, controller, &jobs.Items[0], pod)
			reconcile()
			require.Nil(t, cluster.Status.OperationLock)
			runRestore()
			require.NotNil(t, request.Status.Execution)
			require.Equal(t, api.RestoreExecutionStageCreated, request.Status.Execution.Stage)
			reconcile()
			require.NotNil(t, cluster.Status.OperationLock)
			require.Equal(t, api.ClusterOperationRestore, cluster.Status.OperationLock.Operation)
		})
	}
}

func TestRollingCompletionResumesAfterRestoreReleasesLock(t *testing.T) {
	cluster := newMinimalClusterObj(newTestNamespace(t), "completed-upgrade")
	cluster.Spec.Upgrade = &api.UpgradeConfig{JWTAuthRole: "upgrade", Image: "upgrade:test"}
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
	job, pod := createActiveStepDown(t, controller, cluster)
	// Exercise lock takeover and release without running a restore executor.
	lock := opslifecycle.OperationLock{Operation: api.ClusterOperationRestore, Holder: "restore"}
	require.NoError(t, opslifecycle.AcquireWithReader(ctx, k8sClient, controller, cluster, lock,
		opslifecycle.AcquireOptions{Force: true}))
	reconcile := func() error {
		t.Helper()
		key := client.ObjectKeyFromObject(cluster)
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		manager := rolling.NewManager(controller, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").
			WithReader(k8sClient).WithAdminOpsStatusMutator(mutate)
		result, err := manager.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		if err == nil && cluster.Status.Upgrade != nil {
			require.Positive(t, result.RequeueAfter)
		}
		return err
	}
	checkpoint := cluster.Status.Upgrade.DeepCopy()
	require.NoError(t, reconcile())
	require.True(t, lock.IsHeldBy(cluster.Status.OperationLock))
	require.Equal(t, checkpoint, cluster.Status.Upgrade)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.Nil(t, job.DeletionTimestamp)

	require.NoError(t, opslifecycle.ReleaseWithReader(ctx, k8sClient, controller, cluster, lock))
	// Pause after the lock read. The optimistic patch must conflict, and
	// its retry must leave the paused cluster unlocked.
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
	manager := rolling.NewManager(racing, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").WithReader(k8sClient)
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.True(t, cluster.Spec.Paused)
	require.Nil(t, cluster.Status.OperationLock)
	require.Equal(t, checkpoint, cluster.Status.Upgrade)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.Nil(t, job.DeletionTimestamp)

	cluster.Spec.Paused = false
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.ErrorIs(t, reconcile(), operatorerrors.ErrTransientKubernetesAPI)
	require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
	require.Equal(t, checkpoint, cluster.Status.Upgrade)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job))
	finishStepDownDeletion(t, controller, job, pod)
	require.NoError(t, reconcile())
	require.Nil(t, cluster.Status.Upgrade)
	require.NoError(t, reconcile())
	require.Nil(t, cluster.Status.OperationLock)
}

func requireRollingUpgradeLock(t *testing.T, controller client.Client, cluster *api.OpenBaoCluster) {
	t.Helper()
	lock, err := core.AcquireUpgradeLockWithReader(ctx, k8sClient, controller, logr.Discard(), cluster, "upgrade")
	require.NoError(t, err)
	require.False(t, lock.Blocked)
}

func createActiveStepDown(
	t *testing.T, controller client.Client, cluster *api.OpenBaoCluster,
) (*batchv1.Job, *corev1.Pod) {
	t.Helper()
	runID := upgrade.RollingStepDownRunID(cluster, cluster.Name+"-2")
	jobs := upgrade.ExecutorJobs{Client: controller, Reader: k8sClient, Scheme: k8sScheme}
	result, err := jobs.Ensure(ctx, logr.Discard(), cluster,
		upgrade.ExecutorActionRollingStepDownLeader, runID, portworkload.StableVoterRevision(cluster), "",
		func(context.Context) error { return nil })
	require.NoError(t, err)
	job := &batchv1.Job{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: result.Name}, job))
	// Envtest has no Job controller. Supply its active count and dependent Pod.
	job.Status.Active = 1
	require.NoError(t, controller.Status().Update(ctx, job))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-executor", Namespace: cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Spec: job.Spec.Template.Spec,
	}
	require.NoError(t, controller.Create(ctx, pod))
	return job, pod
}

func finishStepDownDeletion(t *testing.T, controller client.Client, job *batchv1.Job, pod *corev1.Pod) {
	t.Helper()
	// Simulate foreground garbage collection only after the dependent Pod is gone.
	require.NotNil(t, job.DeletionTimestamp)
	require.Equal(t, []string{metav1.FinalizerDeleteDependents}, job.Finalizers)
	require.NoError(t, controller.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})))
	job.Finalizers = nil
	require.NoError(t, controller.Update(ctx, job))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})))
}
