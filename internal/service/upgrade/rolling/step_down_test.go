package rolling

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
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
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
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

func stepDownCluster() *api.OpenBaoCluster {
	return &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNamespace},
		Spec:       api.OpenBaoClusterSpec{Replicas: 3, TLS: api.TLSConfig{Enabled: true}},
		Status: api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{
			ExecutionID: "test-execution", TargetVersion: "2.5.0", FromVersion: "2.4.4",
		}},
	}
}

func stepDownManager(factory raftops.OpenBaoClientFactory, objects ...client.Object) *Manager {
	scheme := newScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), factory, nil)
}

func pendingStepDown(t *testing.T, started *metav1.Time, created metav1.Time) (*api.UpgradeProgress, bool, error) {
	t.Helper()
	cluster := stepDownCluster()
	cluster.Status.Upgrade.StartedAt = started
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c1-0"}}
	job := runningStepDown(cluster, target.Name)
	job.CreationTimestamp = created
	m := stepDownManager(func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		t.Fatal("an unfinished Job cannot confirm leadership transfer")
		return nil, nil
	}, job)
	done, err := m.stepDownLeader(t.Context(), testr.New(t), cluster, nil, target)
	return cluster.Status.Upgrade, done, err
}

func requireStepDownTimeout(t *testing.T, progress *api.UpgradeProgress, done bool, err error) {
	t.Helper()
	require.ErrorContains(t, err, "step-down timeout for pod c1-0")
	require.False(t, done)
	require.NotNil(t, progress)
	require.NotNil(t, progress.Failure)
	require.Equal(t, "StepDownTimeout", progress.Failure.Reason)
	require.Equal(t, "Leader step-down timed out for pod c1-0", progress.Failure.Message)
	require.Nil(t, progress.LastStepDownTime)
}

func TestStepDownLeader_DoesNotTimeoutFromUpgradeStart(t *testing.T) {
	started := metav1.NewTime(time.Now().Add(-20 * time.Minute))
	progress, done, err := pendingStepDown(t, &started, metav1.NewTime(time.Now().Add(-10*time.Second)))
	require.NoError(t, err)
	require.False(t, done)
	require.Nil(t, progress.Failure)
}

func TestStepDownLeader_WaitsForJobCreationTime(t *testing.T) {
	progress, done, err := pendingStepDown(t, nil, metav1.Time{})
	require.NoError(t, err)
	require.False(t, done)
	require.Nil(t, progress.Failure)
}

func TestStepDownLeader_TimesOutBasedOnJobAge(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-(upgrade.DefaultStepDownTimeout + time.Second)))
	progress, done, err := pendingStepDown(t, nil, created)
	requireStepDownTimeout(t, progress, done, err)
}

func TestStepDownLeader_UnfinishedJobBlocksProbe(t *testing.T) {
	cluster := stepDownCluster()
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "c1-0", Namespace: testNamespace, Labels: map[string]string{portopenbao.LabelActive: "true"},
	}}
	job := runningStepDown(cluster, target.Name)
	job.CreationTimestamp = metav1.NewTime(time.Now().Add(-(upgrade.DefaultStepDownTimeout + time.Second)))
	// An active Pod takes precedence over the completion condition.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	m := stepDownManager(func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		t.Fatal("an active Job must time out before a leadership probe")
		return nil, nil
	}, job, target, testClusterCASecret(cluster))
	done, err := m.stepDownLeader(t.Context(), testr.New(t), cluster, nil, target)
	requireStepDownTimeout(t, cluster.Status.Upgrade, done, err)
}

// The active label can outlive a transfer. Supply a target and trust bundle
// so a missing probe cannot masquerade as a failed probe.
func probeAfterStepDown(t *testing.T, age time.Duration, leader bool, probeErr error) (*api.UpgradeProgress, bool, error) {
	t.Helper()
	cluster := stepDownCluster()
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "c1-0", Namespace: testNamespace, Labels: map[string]string{portopenbao.LabelActive: "true"},
	}}
	job := runningStepDown(cluster, target.Name)
	job.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
	job.Status = batchv1.JobStatus{
		Succeeded:  1,
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	}

	probed := false
	m := stepDownManager(func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		require.Equal(t, "https://c1-0.c1.ns1.svc:8200", config.BaseURL)
		require.Equal(t, []byte("fake-ca"), config.CACert)
		return &openbaoapi.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) {
			probed = true
			return leader, probeErr
		}}, nil
	}, job, target, testClusterCASecret(cluster))
	done, err := m.stepDownLeader(t.Context(), testr.New(t), cluster, nil, target)
	require.True(t, probed, "a completed Job alone cannot establish transfer or timeout")
	return cluster.Status.Upgrade, done, err
}

func TestStepDownLeader_FailsWhenSucceededJobStillLeavesTargetAsLeader(t *testing.T) {
	progress, done, err := probeAfterStepDown(t, upgrade.DefaultStepDownTimeout+30*time.Second, true, nil)
	requireStepDownTimeout(t, progress, done, err)
}

func TestStepDownLeader_WaitsForCurrentLeader(t *testing.T) {
	progress, done, err := probeAfterStepDown(t, 5*time.Second, true, nil)
	require.NoError(t, err)
	require.False(t, done)
	require.Nil(t, progress.Failure)
	require.Nil(t, progress.LastStepDownTime)
}

func TestStepDownLeader_VerifiesTransferViaAPIWhenLabelsLag(t *testing.T) {
	progress, done, err := probeAfterStepDown(t, 5*time.Second, false, nil)
	require.NoError(t, err)
	require.True(t, done)
	require.NotNil(t, progress.LastStepDownTime)
	require.Nil(t, progress.Failure)
}

func TestStepDownLeader_ExpiredSuccessNeedsFreshLeadership(t *testing.T) {
	for _, tc := range []struct {
		name        string
		probeErr    error
		transferred bool
	}{
		{name: "target is a follower", transferred: true},
		{name: "leadership unknown", probeErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			progress, done, err := probeAfterStepDown(t, upgrade.DefaultStepDownTimeout+30*time.Second, false, tc.probeErr)
			require.NoError(t, err)
			require.Equal(t, tc.transferred, done)
			require.Equal(t, tc.transferred, progress.LastStepDownTime != nil)
			require.Nil(t, progress.Failure)
		})
	}
}

func TestStepDownLeader_SkipsJobWhenTargetPodIsNotLeader(t *testing.T) {
	cluster := stepDownCluster()
	cluster.Spec.TLS.Enabled = false
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c1-1"}}
	probed := false
	m := stepDownManager(func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) {
			probed = true
			return false, nil
		}}, nil
	}, testClusterCASecret(cluster))
	done, err := m.stepDownLeader(t.Context(), testr.New(t), cluster, nil, target)
	require.NoError(t, err)
	require.True(t, probed)
	require.True(t, done)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(t.Context(), jobs))
	require.Empty(t, jobs.Items)
}

func TestStepDownLeader_PassesStableRevisionToExecutorJob(t *testing.T) {
	const stableRevision = "active-revision"
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNamespace, UID: "cluster-uid"},
		Spec: api.OpenBaoClusterSpec{
			Replicas: 3,
			Upgrade:  &api.UpgradeConfig{Image: "openbao-upgrade:test", JWTAuthRole: "upgrade-role"},
		},
		Status: api.OpenBaoClusterStatus{
			AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate,
			Upgrade: &api.UpgradeProgress{
				ExecutionID: "test-execution", TargetVersion: "2.6.2", FromVersion: "2.5.5",
			},
		},
	}
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: stableRevision})
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "c1-active-revision", Namespace: testNamespace}}
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c1-active-revision-0", Namespace: testNamespace}}
	adoptRetryResetObjects(cluster, sts, target)
	m := stepDownManager(func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) {
			return true, nil
		}}, nil
	}, cluster, sts, target)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(target), target))
	m.WithVoterRolloutGuard(renderingRetryGuard{})
	done, err := m.stepDownLeader(t.Context(), testr.New(t), cluster, sts, target)
	require.NoError(t, err)
	require.False(t, done, "the executor Job still has to run")

	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: testNamespace, Name: rollingStepDownJobName(cluster, target.Name)}
	require.NoError(t, m.client.Get(t.Context(), key, job))
	require.Equal(t, "rolling-stepdown-leader", job.Annotations["openbao.org/upgrade-action"])
	require.Equal(t, "test-execution/c1-active-revision-0", job.Annotations["openbao.org/upgrade-run-id"])
	foundRevision := false
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == constants.EnvUpgradeVoterRevision {
			foundRevision = true
			require.Equal(t, stableRevision, env.Value, constants.EnvUpgradeVoterRevision)
		}
	}
	require.True(t, foundRevision, "step-down Job is missing %s", constants.EnvUpgradeVoterRevision)
}

func TestEnsureTargetPodLeadershipTransferred_SkipsSingleReplicaStepDown(t *testing.T) {
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNamespace},
		Spec:       api.OpenBaoClusterSpec{Replicas: 1},
		Status:     api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{TargetVersion: "2.5.0", FromVersion: "2.4.4"}},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: testNamespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
	}
	m := stepDownManager(func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		t.Fatal("client factory should not be called for single-replica step-down skip")
		return nil, nil
	}, sts)
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c1-0"}}
	done, err := m.ensureTargetPodLeadershipTransferred(t.Context(), testr.New(t), cluster, sts, target)
	require.NoError(t, err)
	require.True(t, done)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(t.Context(), jobs, client.InNamespace(testNamespace)))
	require.Empty(t, jobs.Items)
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
			// A temporary read error and then a confirmed active Job both hold the partition.
			for range 2 {
				result, err := m.reconcileUpgradeExecution(t.Context(), logr.Discard(), cluster)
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
			require.Positive(t, result.RequeueAfter, "wait for retirement or requeue after releasing the lock")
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
			require.NoError(t, upgrade.RecordRetry(c.Status.UpgradeRequests, &c.Status, upgrade.RetryRequest(c)))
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
	_, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
	require.NotNil(t, job.DeletionTimestamp)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade)
	require.NotEmpty(t, upgrade.PendingRetry(cluster))
	require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
	job.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), job))
	_, err = m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Nil(t, cluster.Status.Upgrade)
	require.Empty(t, upgrade.PendingRetry(cluster))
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
