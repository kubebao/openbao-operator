package rolling

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func runningStepDown(cluster *api.OpenBaoCluster, pod string) *batchv1.Job {
	return managedRollingJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: rollingStepDownJobName(cluster, pod), Namespace: cluster.Namespace, UID: "old-executor",
			CreationTimestamp: metav1.Now(),
			Annotations: map[string]string{
				"openbao.org/upgrade-run-id": upgrade.RollingStepDownRunID(cluster, pod),
				"openbao.org/upgrade-action": string(upgrade.ExecutorActionRollingStepDownLeader),
			},
		}, Status: batchv1.JobStatus{Active: 1},
	}, cluster)
}

func heldUpgradeLock() *api.OperationLockStatus {
	return &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
}

func TestRollingWaitsForStepDownAfterLeadershipMoves(t *testing.T) {
	for _, tc := range []struct {
		name, revision string
		readErr        error
	}{
		{"waiting for replacement", oldRaftRevision, apierrors.NewTooManyRequests("busy", 1)},
		{"already updated", updatedRaftRevision, apierrors.NewTimeoutError("timeout", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, sts, observer := rollingRaftFixture(t, 3)
			for _, name := range []string{"bao-0", "bao-1", "bao-2"} {
				pod := &corev1.Pod{}
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, pod))
				pod.Labels[portopenbao.LabelActive] = strconv.FormatBool(name == "bao-0")
				pod.Labels[portopenbao.LabelSealed] = strconv.FormatBool(false)
				pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
				if name == "bao-2" {
					pod.Labels[appsv1.StatefulSetRevisionLabel] = tc.revision
				}
				require.NoError(t, m.client.Update(t.Context(), pod))
			}
			job := runningStepDown(cluster, "bao-2")
			require.NoError(t, m.client.Create(t.Context(), job))
			reader, ok := m.client.(client.WithWatch)
			require.True(t, ok)
			reads := 0
			m.WithReader(interceptor.NewClient(reader, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						reads++
						if reads == 1 {
							return tc.readErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}))
			metrics := upgrade.NewMetrics(cluster.Namespace, cluster.Name)
			// A temporary read error and then a confirmed active Job both hold the partition.
			for range 2 {
				result, err := m.reconcileUpgradeExecution(t.Context(), logr.Discard(), cluster, metrics, "rolling")
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.Nil(t, cluster.Status.Upgrade.Failure)
			}
			require.Equal(t, 2, reads)
			require.Zero(t, observer.observations)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
		})
	}
}

func TestFailedUpgradeRetiresOnlyUnfinishedStepDowns(t *testing.T) {
	failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}
	complete := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	for _, tc := range []struct {
		name     string
		status   batchv1.JobStatus
		finished bool
	}{
		{"successful", batchv1.JobStatus{Conditions: []batchv1.JobCondition{complete}}, true},
		{"failed", batchv1.JobStatus{Conditions: []batchv1.JobCondition{failed}}, true},
		{"failed Pod only", batchv1.JobStatus{Failed: 1}, false},
		{"successful Pod only", batchv1.JobStatus{Succeeded: 1}, false},
		{"failure target", batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue}}}, false},
		{"active", batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{complete}}, false},
		{"terminating", batchv1.JobStatus{Terminating: ptr.To(int32(1)), Conditions: []batchv1.JobCondition{failed}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := retryExecutionCluster()
			cluster.Spec.Upgrade.Requests = nil
			cluster.Status.OperationLock = heldUpgradeLock()
			cluster.Status.Initialized = true
			job := runningStepDown(cluster, "execution-2")
			job.Finalizers = []string{"test.openbao.org/hold"}
			job.Status = tc.status
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(cluster, job).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			m := &Manager{client: c, reader: c}
			result, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			require.Equal(t, tc.finished, job.DeletionTimestamp == nil)
			require.Equal(t, tc.finished, cluster.Status.OperationLock == nil)
			require.Equal(t, tc.finished, result.RequeueAfter == 0)
		})
	}
}

const supersedingExecutionID = "newer"

func TestRollingLateReleasePreservesNewAttempt(t *testing.T) {
	cluster := retryExecutionCluster()
	cluster.Spec.Upgrade.Requests = nil
	cluster.Status.Initialized = true
	cluster.Status.OperationLock = heldUpgradeLock()
	base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(cluster).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	changed := false
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			const statusSubresource = "status"
			if !changed && sub == statusSubresource {
				changed = true
				fresh := &api.OpenBaoCluster{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), fresh))
				fresh.Status.Upgrade.ExecutionID = supersedingExecutionID
				fresh.Status.Upgrade.Failure = nil
				require.NoError(t, c.Status().Update(ctx, fresh))
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	m := &Manager{client: c, reader: base}
	_, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, supersedingExecutionID, cluster.Status.Upgrade.ExecutionID)
	require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
}

func TestStepDownRetirementPreservesUnrelatedWork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action upgradeAction
		change func(*api.OpenBaoCluster, *batchv1.Job)
	}{
		{"previous cluster", upgradeWaitForRetry, func(_ *api.OpenBaoCluster, j *batchv1.Job) { j.OwnerReferences[0].UID = "previous" }},
		{"other run", upgradeRetry, func(_ *api.OpenBaoCluster, j *batchv1.Job) { j.Annotations["openbao.org/upgrade-run-id"] = "other" }},
		{"other action", upgradeRetarget, func(_ *api.OpenBaoCluster, j *batchv1.Job) { j.Annotations["openbao.org/upgrade-action"] = "other" }},
		{"other holder", upgradeWaitForRetry, func(c *api.OpenBaoCluster, _ *batchv1.Job) {
			c.Status.OperationLock.Operation = api.ClusterOperationRestore
		}},
		{"reacquired reservation", upgradeRetry, func(c *api.OpenBaoCluster, _ *batchv1.Job) {
			c.Status.OperationLock.AcquiredAt = ptr.To(metav1.Now())
		}},
		{"restore hold", upgradeRetarget, func(c *api.OpenBaoCluster, _ *batchv1.Job) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "active"}
		}},
		{"break glass", upgradeWaitForRetry, func(c *api.OpenBaoCluster, _ *batchv1.Job) {
			c.Status.BreakGlass = &api.BreakGlassStatus{Active: true}
		}},
		{"new attempt", upgradeRetry, func(c *api.OpenBaoCluster, _ *batchv1.Job) { c.Status.Upgrade.ExecutionID = supersedingExecutionID }},
		{"handled retry", upgradeRetarget, func(c *api.OpenBaoCluster, j *batchv1.Job) {
			upgrade.MarkRetryRequestHandled(&c.Status, upgrade.Requests(c).Retry)
			j.CreationTimestamp = metav1.Time{}
		}},
		{"older legacy Job", upgradeWaitForRetry, func(_ *api.OpenBaoCluster, j *batchv1.Job) { j.CreationTimestamp = metav1.NewTime(time.Unix(1, 0)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := retryExecutionCluster()
			cluster.Status.OperationLock = heldUpgradeLock()
			cluster.Status.Upgrade.ExecutionID = ""
			cluster.Status.Upgrade.StartedAt = ptr.To(metav1.NewTime(time.Unix(10, 0)))
			job := runningStepDown(cluster, "execution-2")
			live := cluster.DeepCopy()
			tc.change(live, job)
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(live, job).Build()
			m := &Manager{client: c, reader: c}
			require.Error(t, m.retireStepDownJobs(t.Context(), logr.Discard(), cluster, tc.action))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			require.Nil(t, job.DeletionTimestamp)
		})
	}
}

func TestRollingCompletionRetiresEarlierStepDownBeforeClearingProgress(t *testing.T) {
	cluster := retryExecutionCluster()
	cluster.Status.Initialized = true
	cluster.Status.OperationLock = heldUpgradeLock()
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Spec.Replicas = 1
	progress := cluster.Status.Upgrade
	progress.ExecutionID, progress.StartedAt = "", nil
	progress.CurrentPartition = 0
	progress.CompletedPods = []int32{2, 1, 0}
	progress.CompletedAt = ptr.To(metav1.Now())
	progress.Failure = nil
	job := runningStepDown(cluster, "execution-2")
	job.Finalizers = []string{"test.openbao.org/hold"}
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
		WithObjects(withoutUpgradeStatus(cluster), job).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	seedUpgradeStatus(t, c, cluster)
	m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
	result, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.Empty(t, result.Acknowledgements.Retry)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
	require.NotNil(t, job.DeletionTimestamp)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade)
	require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
	require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
	job.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), job))
	_, err = m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Nil(t, cluster.Status.Upgrade)
	require.Empty(t, upgrade.PendingRequests(cluster).Retry)
}

func TestRollingCompletionRejectsStaleLockAcquisition(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"paused", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
		{"new attempt", func(c *api.OpenBaoCluster) { c.Status.Upgrade.ExecutionID = supersedingExecutionID }},
		{"retired checkpoint", func(c *api.OpenBaoCluster) { c.Status.Upgrade = nil }},
		{"changed version", func(c *api.OpenBaoCluster) { c.Status.CurrentVersion = c.Status.Upgrade.FromVersion }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := retryExecutionCluster()
			cluster.Status.CurrentVersion = cluster.Spec.Version
			progress := cluster.Status.Upgrade
			progress.CompletedAt, progress.Failure = ptr.To(metav1.Now()), nil
			progress.CurrentPartition, progress.CompletedPods = 0, []int32{2, 1, 0}
			job := runningStepDown(cluster, "execution-2")
			live := cluster.DeepCopy()
			tc.change(live)
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(live, job).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			m := &Manager{client: c, reader: c}
			err := m.retireStepDownJobs(t.Context(), logr.Discard(), cluster, upgradeIdle)
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			require.Nil(t, live.Status.OperationLock)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			require.Nil(t, job.DeletionTimestamp)
		})
	}
}

func TestRollingCompletionWaitsForRestoreBeforeRetiring(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run("runningJob="+strconv.FormatBool(running), func(t *testing.T) {
			c := retryExecutionCluster()
			c.Status.Initialized = true
			c.Status.CurrentVersion = c.Spec.Version
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore"}
			progress := c.Status.Upgrade
			progress.CompletedAt, progress.Failure = ptr.To(metav1.Now()), nil
			progress.CurrentPartition, progress.CompletedPods = 0, []int32{2, 1, 0}
			objects := []client.Object{withoutUpgradeStatus(c)}
			if running {
				objects = append(objects, runningStepDown(c, "execution-2"))
			}
			live := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(objects...).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, live, c)
			m := &Manager{client: live, reader: live, adminOpsMutator: testAdminOpsMutator(live)}
			before := c.Status.DeepCopy()
			result, err := m.Reconcile(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(c), c))
			require.Equal(t, before.Upgrade, c.Status.Upgrade)
			require.Equal(t, before.OperationLock, c.Status.OperationLock)
			if running {
				require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(objects[1]), objects[1]))
				require.Nil(t, objects[1].GetDeletionTimestamp())
			}
		})
	}
}
