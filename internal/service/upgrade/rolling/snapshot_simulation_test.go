package rolling

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	mock "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/test/lifecycle"
	evidence "github.com/kubebao/openbao-operator/test/lifecycle/backup"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/recovery"
	contract "github.com/kubebao/openbao-operator/test/lifecycle/upgrade"
	"github.com/kubebao/openbao-operator/test/simulation"
)

const (
	snapshotDesiredVersion = "2.6.2"
	snapshotOriginalImage  = "source:test"
	snapshotDesiredImage   = "target" // published by setStartPublication
	snapshotFailedID       = "attempt-a"
)

func newSnapshotStore(t *testing.T, accepted bool) (client.Client, client.ObjectKey) {
	t.Helper()
	cluster, objects := rollingLifecycleObjects(false)
	cluster.UID = "snapshot-owner"
	cluster.Spec.Replicas = 3
	cluster.Status.Initialized = true
	cluster.Spec.Upgrade = &api.UpgradeConfig{Image: "executor:test", JWTAuthRole: "upgrade", PreUpgradeSnapshot: true}
	cluster.Spec.Backup = &api.BackupSchedule{
		Image: "backup:test", JWTAuthRole: "backup", Schedule: "0 2 * * *",
		Target: api.BackupTarget{Endpoint: "https://backup.example.org", Bucket: "test"},
	}
	sts := objects[0].(*appsv1.StatefulSet)
	sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
	sts.Generation = 1
	setStartPublication(cluster, sts)
	if accepted {
		sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
	} else {
		sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Status.CurrentVersion
		sts.Annotations[constants.AnnotationResolvedMainImage] = snapshotOriginalImage
		sts.Spec.Template.Spec.Containers[0].Image = snapshotOriginalImage
		sts.Status.UpdateRevision = oldRaftRevision
		sts.Status.UpdatedReplicas = cluster.Spec.Replicas
	}
	pod := objects[1].(*corev1.Pod)
	pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: snapshotOriginalImage}}
	pod.Labels[bao.LabelActive] = strconv.FormatBool(true)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	for ordinal := 1; ordinal < 3; ordinal++ {
		sibling := pod.DeepCopy()
		sibling.Name = fmt.Sprintf("%s-%d", cluster.Name, ordinal)
		sibling.Labels[bao.LabelActive] = strconv.FormatBool(false)
		objects = append(objects, sibling)
	}
	cluster.Namespace = "snapshot-sim"
	for _, obj := range objects {
		obj.SetNamespace(cluster.Namespace)
	}
	adoptRetryResetObjects(cluster, sts, objects[1:]...)
	store := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
		WithObjects(append(objects, cluster)...).WithReturnManagedFields().WithStatusSubresource(cluster).Build()
	return store, client.ObjectKeyFromObject(cluster)
}

func newSnapshotManager(c, live client.Client) *Manager {
	factory := func(cfg bao.ClientConfig) (bao.ClusterActions, error) {
		return &mock.MockClusterActions{
			IsHealthyFunc: func(context.Context) (bool, error) { return true, nil },
			IsLeaderFunc:  func(context.Context) (bool, error) { return strings.Contains(cfg.BaseURL, "-0."), nil },
		}, nil
	}
	snapshots := snapshotBackups(c).WithReader(live)
	return newManagerWithClientFactory(c, c.Scheme(), snapshots, factory, nil).
		WithReader(live).WithAdminOpsStatusMutator(testAdminOpsMutator(live)).WithVoterRolloutGuard(renderingRetryGuard{})
}

// The production manager owns the Job and rollout decision. The actor owns
// the workload publication, authorization, Job status and artifact store.
// This scenario stops at the first disruptive submission. V1 checks Raft.
type snapshotWorld struct {
	client.Client
	t                  *testing.T
	key                client.ObjectKey
	schedule           *simulation.Schedule
	manager            *Manager
	cached             snapshotClient
	jobs               []client.ObjectKey
	cleaned            *batchv1.Job
	origins            map[types.UID]evidence.Job
	captures           map[types.UID]lifecycle.SnapshotEvent
	observations       []lifecycle.SnapshotEvent
	request            contract.Attempt
	requestSeq         int
	image              string
	read               *api.OpenBaoCluster
	voters             *appsv1.StatefulSet
	pods               map[client.ObjectKey]metav1.ObjectMeta
	preparedAttempt    string
	lastJobStart       int
	selected           map[string]types.UID
	scenario           snapshotScenario
	preparationBlocked bool
	published          bool
	policyFixed        bool
	failures           int
	released           bool
	finding            history.Finding
}

type snapshotScenario string

const (
	resubmitUpgrade snapshotScenario = "failed Job and resubmission"
	delayedJob      snapshotScenario = "old Job succeeds after withdrawal"
	retryUpgrade    snapshotScenario = "explicit retry of an accepted upgrade"
	retryWorker     snapshotScenario = "worker recovers under the original Job"
	retryRunning    snapshotScenario = "retry changes while the worker is running"
	restartCaptured snapshotScenario = "restart before delivery of a successful capture"
	restartPrepared snapshotScenario = "restart after a durable receipt and Job cleanup"
	changedDefault  snapshotScenario = "new target at the same generation"
)

func (s snapshotScenario) accepted() bool {
	return s == retryUpgrade || s == retryRunning
}

func newSnapshotWorld(t *testing.T, scenario snapshotScenario) *snapshotWorld {
	t.Helper()
	c, key := newSnapshotStore(t, scenario.accepted())
	w := &snapshotWorld{
		Client: c, t: t, key: key, scenario: scenario, image: snapshotDesiredImage,
		origins: map[types.UID]evidence.Job{}, captures: map[types.UID]lifecycle.SnapshotEvent{},
	}
	if scenario == changedDefault {
		w.image = "target:initial-default"
	}
	w.schedule = simulation.New(time.Now().UTC(), w.controllers)
	if scenario.accepted() {
		w.seedFailedUpgrade()
	}
	return w
}

func (w *snapshotWorld) runUntil(done func() bool) error {
	limits := simulation.Limits{MaxDuration: time.Minute, MaxReconciles: 32, MaxEvents: 60}
	return w.schedule.RunUntil(limits, done)
}

func TestRollingSnapshotSimulation(t *testing.T) {
	for _, scenario := range []snapshotScenario{
		resubmitUpgrade, delayedJob, retryUpgrade, retryWorker, retryRunning, restartCaptured, restartPrepared, changedDefault,
	} {
		t.Run(string(scenario), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSnapshotWorld(t, scenario)
				t.Cleanup(w.save)
				w.scheduleRecovery()
				err := w.runUntil(func() bool { return w.released })
				require.NoError(t, err, "schedule %+v", w.schedule.Trace())
				w.verify()
			})
		})
	}
}

func pendingSnapshot(t *testing.T) *snapshotWorld {
	t.Helper()
	w := newSnapshotWorld(t, retryRunning)
	w.trigger()
	require.NoError(t, w.runUntil(func() bool { return len(w.jobs) == 1 }))
	w.policyFixed = true
	return w
}

func TestSnapshotJobReadersRecordOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := pendingSnapshot(t)
		w.finish(0, batchv1.JobComplete)
		for _, tc := range []struct {
			reader client.Reader
			want   lifecycle.SnapshotKind
		}{
			{w.cached, lifecycle.SnapshotNotice},
			{snapshotClient{snapshotWorld: w}, lifecycle.SnapshotResult},
		} {
			// Compare deliveries of the same Job without depending on which
			// lookup the manager uses or how often it reads the Job.
			start := len(w.observations)
			require.NoError(t, tc.reader.List(t.Context(), &batchv1.JobList{}))
			mid := len(w.observations)
			require.Greater(t, mid, start)
			require.Equal(t, tc.want, w.observations[mid-1].Kind)
			require.NoError(t, tc.reader.Get(t.Context(), w.jobs[0], &batchv1.Job{}))
			require.Equal(t, w.observations[start:mid], w.observations[mid:])
		}
	})
}

func TestSnapshotJobReadersRejectStaleSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := pendingSnapshot(t)
		// The worker produced the artifact. Only the cache reports
		// completion for this Job name and UID.
		j := w.workerResult(0, batchv1.JobComplete)
		w.cached.jobView.Deliver(j)
		receipt := evidence.Receipt{
			Execution: w.origins[j.UID].Execution, Succeeded: true, CaptureID: w.captures[j.UID].CaptureID,
		}
		w.trigger()
		err := w.runUntil(func() bool { return w.sawResult(lifecycle.SnapshotNotice, receipt) })
		require.NoError(t, err, "cleanup must receive the cached success without attempting a reset")
		require.NotEmpty(t, receipt.CaptureID)
		require.False(t, w.sawResult(lifecycle.SnapshotResult, receipt))
		w.checkBlocked()
		require.Empty(t, w.selected)
		require.Empty(t, w.job(0).Status.Conditions)

		// Negative control. The same manager now reads the cached Job for
		// the retry decision. Reject the resulting delete at submission.
		w.manager.WithReader(w.cached)
		w.trigger()
		err = w.runUntil(func() bool { return w.finding.Attempt != 0 })
		require.ErrorContains(t, err, "unsafe voter delete")
		require.False(t, w.released)
		require.Empty(t, w.job(0).Status.Conditions)
		require.Equal(t, history.Fail, w.finding.Verdict)
		require.Equal(t, "RecoveryEvidenceCurrent", w.finding.Rule)
		require.Equal(t, "selected Job has no verified capture", w.finding.Reason)
		require.Equal(t, w.finding, lifecycle.CheckSnapshot(w.trace().Events))
	})
}

// A failed, accepted operation has a retry decision. A pre-start snapshot
// failure without an upgrade checkpoint is withdrawn and resubmitted instead.
func (w *snapshotWorld) seedFailedUpgrade() {
	c := w.cluster()
	c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "retry-a"}
	require.NoError(w.t, w.Update(w.t.Context(), c))
	now := metav1.Now()
	c.Status.Upgrade = &api.UpgradeProgress{
		ExecutionID: snapshotFailedID, FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version,
		StartedAt: &now, CurrentPartition: 3,
		Failure: &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady, At: &now},
	}
	require.NoError(w.t, w.Client.Status().Update(w.t.Context(), c))
	// The retry resets this voter instead of continuing from its partition.
	unavailable := &corev1.Pod{}
	require.NoError(w.t, w.Get(w.t.Context(), client.ObjectKey{Namespace: w.key.Namespace, Name: w.key.Name + "-2"}, unavailable))
	unavailable.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(w.t, w.Client.Status().Update(w.t.Context(), unavailable))
}

func (w *snapshotWorld) scheduleRecovery() {
	if w.scenario == restartCaptured || w.scenario == restartPrepared {
		w.scheduleReceiptRecovery()
		return
	}
	terminal := w.scenario == resubmitUpgrade || w.scenario == retryUpgrade
	firstFailure := 1
	t := w.t
	if w.scenario == retryWorker {
		// Isolate the prerequisite from the snapshot gate. No snapshot
		// exists yet, so only the missing candidate can block preparation.
		w.preparationBlocked = true
		firstFailure = 2
		w.after(1, "allow preparation", func() {
			w.checkBlocked()
			require.Empty(t, w.jobs)
			require.Nil(t, w.cluster().Status.OperationLock)
			w.preparationBlocked = false
			w.trigger()
		})
	}
	w.trigger()
	w.after(firstFailure, "first worker fails", func() { w.finish(0, "") })
	w.after(6, "worker retry", func() {
		w.checkBlocked()
		require.Zero(t, w.failures)
		if terminal {
			w.finish(0, batchv1.JobFailed)
		}
	})
	w.after(11, "restart", func() {
		if terminal {
			require.Positive(t, w.failures)
		}
		w.schedule.Restart()
		w.trigger()
	})
	w.after(12, "repair policy", func() { w.policyFixed = true; w.trigger() })
	w.after(14, "check retained Job", func() {
		w.checkBlocked()
		require.Len(t, w.jobs, 1)
		require.EqualValues(t, 1, w.cluster().Generation)
		require.Equal(t, types.UID("snapshot-1"), w.job(0).UID)
		require.Nil(t, w.job(0).Spec.TTLSecondsAfterFinished)
		if terminal {
			require.GreaterOrEqual(t, w.failures, 3)
		}
		switch w.scenario {
		case resubmitUpgrade, delayedJob:
			w.setRequest(false)
		case changedDefault:
			w.image = snapshotDesiredImage
			w.trigger()
		case retryRunning:
			w.setRequest(true)
		case retryWorker:
			require.Zero(t, w.failures, "one failed Pod cannot settle its Job")
			require.EqualValues(t, 1, w.job(0).Status.Failed)
			require.Empty(t, w.job(0).Status.Conditions)
		}
	})
	if w.scenario == retryRunning {
		w.after(16, "original worker succeeds under the newer retry", func() {
			w.checkBlocked()
			j := w.job(0)
			require.Equal(t, "retry-a", w.origins[j.UID].ResetRequest)
			require.Equal(t, "retry-b", w.cluster().Spec.Upgrade.Requests.Retry)
			w.finish(0, batchv1.JobComplete)
			w.trigger()
		})
		return
	}
	if w.scenario == retryWorker {
		// The worker can recover within the Pod retry budget. A change
		// of Job UID here would discard an in-flight recovery point.
		w.after(15, "hold preparation again", func() { w.preparationBlocked = true; w.trigger() })
		w.after(16, "retry succeeds in the original Job", func() {
			w.checkBlocked()
			require.NotNil(t, w.cluster().Status.OperationLock)
			w.finish(0, batchv1.JobComplete)
			w.trigger()
		})
		w.after(18, "resume after successful snapshot", func() {
			// A terminal Job needs no reservation. Success alone cannot
			// publish or commit an upgrade while the prerequisite is held.
			w.checkBlocked()
			require.Nil(t, w.cluster().Status.OperationLock)
			require.EqualValues(t, 1, w.job(0).Status.Succeeded)
			w.preparationBlocked = false
			w.trigger()
		})
		return
	}
	if w.scenario == delayedJob || w.scenario == changedDefault {
		// Withdrawal can race a worker. Cancellation is not proof of
		// termination. Only the Job controller settles the old attempt.
		w.after(15, "superseded worker still running", func() {
			w.checkBlocked()
			require.Len(t, w.jobs, 1)
			require.NotNil(t, w.cluster().Status.OperationLock)
			require.Nil(t, w.job(0).Spec.TTLSecondsAfterFinished)
			require.NotNil(t, w.job(0).Spec.ActiveDeadlineSeconds)
		})
		w.after(16, "old worker wins cancellation race", func() {
			w.finish(0, batchv1.JobComplete)
			w.trigger()
		})
	}
	w.after(17, "new request", func() {
		w.checkBlocked()
		if w.scenario == changedDefault {
			require.EqualValues(t, 1, w.cluster().Generation)
			w.trigger()
			return
		}
		if !w.scenario.accepted() {
			require.NotNil(t, w.job(0).Spec.TTLSecondsAfterFinished)
			require.Nil(t, w.cluster().Status.OperationLock)
		}
		w.setRequest(true)
	})
	w.after(20, "deliver previous status", func() {
		require.Len(t, w.jobs, 2)
		require.NotEqual(t, w.job(0).UID, w.job(1).UID)
		require.NotEqual(t, w.jobs[0], w.jobs[1])
		if w.scenario == delayedJob {
			require.EqualValues(t, 1, w.job(0).Status.Succeeded)
		}
		w.trigger()
	})
	if !w.scenario.accepted() {
		w.after(21, "hold preparation", func() { w.preparationBlocked = true; w.trigger() })
		w.after(23, "resume preparation", func() {
			w.checkBlocked()
			require.NotNil(t, w.cluster().Status.OperationLock, "running snapshot lost the reservation")
			w.preparationBlocked = false
			w.trigger()
		})
	}
	w.after(24, "complete new snapshot", func() {
		w.checkBlocked()
		w.finish(1, batchv1.JobComplete)
	})
}

// Exercise the two durable boundaries separately. An edit to the periodic
// schedule changes the generation but leaves the requested snapshot intact.
func (w *snapshotWorld) scheduleReceiptRecovery() {
	w.trigger()
	w.after(1, "edit periodic schedule", func() {
		w.checkBlocked()
		c := w.cluster()
		c.Spec.Backup.Schedule = "0 3 * * *"
		c.Generation++
		require.NoError(w.t, w.Update(w.t.Context(), c))
		w.trigger()
	})
	w.after(2, "capture under the original binding", func() {
		w.checkBlocked()
		w.policyFixed = true
		w.finish(0, batchv1.JobComplete)
		if w.scenario == restartCaptured {
			require.Empty(w.t, w.selected)
			w.schedule.Restart()
		}
		w.trigger()
	})
}

func (w *snapshotWorld) controllers(s *simulation.Schedule) simulation.Controllers {
	w.read = nil
	w.voters = nil
	w.selected = map[string]types.UID{}
	w.cached = snapshotClient{snapshotWorld: w, jobView: simulation.NewView((*batchv1.Job).DeepCopy)}
	w.manager = newSnapshotManager(w.cached, snapshotClient{snapshotWorld: w})
	return simulation.Controllers{"rolling": func() (time.Duration, error) {
		time.Sleep(time.Until(s.Now()))
		cluster := w.cluster()
		w.read = nil
		w.voters = nil
		w.pods = map[client.ObjectKey]metav1.ObjectMeta{}
		w.observeRequest(cluster)
		w.observeReceipt(cluster)
		candidate := &portworkload.UpgradeCandidate{}
		// This fixture has two images. Withdrawal restores the serving
		// image, so there is no candidate to publish on that pass.
		if !w.preparationBlocked && cluster.Spec.Version == snapshotDesiredVersion && cluster.Status.Upgrade == nil {
			dispatch := s.Current().ID
			candidate.Voters = w.set()
			candidate.TargetHash = w.request.TargetHash
			candidate.Publish = func(ctx context.Context, _ logr.Logger, c *api.OpenBaoCluster) (recon.Result, error) {
				require.Equal(w.t, dispatch, s.Current().ID, "reused a previous assessment")
				return w.publish(ctx, c)
			}
		}
		result, err := w.manager.WithCandidate(candidate).Reconcile(w.t.Context(), logr.Discard(), cluster)
		if err != nil {
			if w.released && w.scenario.accepted() && errors.Is(err, operatorerrors.ErrTransientKubernetesAPI) {
				require.ErrorContains(w.t, err, "waiting for the reset voter to rejoin")
				return 0, nil
			}
			if reason, ok := operatorerrors.Reason(err); ok && reason == upgrade.ReasonPreUpgradeBackupFailed {
				w.failures++
				return 0, nil
			}
			return 0, err
		}
		return result.RequeueAfter, nil
	}}
}

func (w *snapshotWorld) trigger() {
	w.t.Helper()
	require.NoError(w.t, w.schedule.Trigger(0, "rolling"))
}

func (w *snapshotWorld) after(seconds int, name string, run func()) {
	w.t.Helper()
	require.NoError(w.t, w.schedule.After(time.Duration(seconds)*time.Second, name, func() error {
		time.Sleep(time.Until(w.schedule.Now()))
		run()
		return nil
	}))
}

func (w *snapshotWorld) cluster() *api.OpenBaoCluster {
	w.t.Helper()
	c := &api.OpenBaoCluster{}
	require.NoError(w.t, w.Get(w.t.Context(), w.key, c))
	return c
}

func (w *snapshotWorld) set() *appsv1.StatefulSet {
	w.t.Helper()
	set := &appsv1.StatefulSet{}
	require.NoError(w.t, w.Get(w.t.Context(), w.key, set))
	return set
}

func (w *snapshotWorld) job(i int) *batchv1.Job {
	w.t.Helper()
	require.Less(w.t, i, len(w.jobs))
	j := &batchv1.Job{}
	require.NoError(w.t, w.Get(w.t.Context(), w.jobs[i], j))
	return j
}

func (w *snapshotWorld) expectedJob() *batchv1.Job {
	w.t.Helper()
	count := 2
	switch w.scenario {
	case retryWorker, retryRunning, restartCaptured, restartPrepared:
		count = 1
	}
	require.Len(w.t, w.jobs, count)
	if w.cleaned != nil {
		require.Equal(w.t, w.jobs[count-1], client.ObjectKeyFromObject(w.cleaned))
		return w.cleaned
	}
	return w.job(count - 1)
}

func (w *snapshotWorld) checkBlocked() {
	w.t.Helper()
	c := w.cluster()
	require.Equal(w.t, "2.6.1", c.Status.CurrentVersion)
	if w.scenario.accepted() {
		require.NotNil(w.t, c.Status.Upgrade)
		require.Equal(w.t, snapshotFailedID, c.Status.Upgrade.ExecutionID)
		require.NotNil(w.t, c.Status.Upgrade.Failure)
		require.Empty(w.t, c.Status.Upgrade.PreUpgradeSnapshotJobName)
		require.Nil(w.t, c.Status.UpgradeRequests)
	} else {
		require.Nil(w.t, c.Status.Upgrade)
	}
	set := w.set()
	if w.scenario.accepted() {
		require.EqualValues(w.t, 3, *set.Spec.UpdateStrategy.RollingUpdate.Partition)
	} else {
		require.False(w.t, w.published)
		require.Equal(w.t, snapshotOriginalImage, set.Spec.Template.Spec.Containers[0].Image)
		require.Equal(w.t, oldRaftRevision, set.Status.UpdateRevision)
	}
	require.False(w.t, w.released)
	for i := range 3 {
		p := &corev1.Pod{}
		name := fmt.Sprintf("%s-%d", w.key.Name, i)
		require.NoError(w.t, w.Get(w.t.Context(), client.ObjectKey{Name: name, Namespace: w.key.Namespace}, p))
		require.Equal(w.t, types.UID(name+"-uid"), p.UID)
		require.Nil(w.t, p.DeletionTimestamp)
	}
}

// Role repair changes the external worker's ability to complete. It cannot
// replace a failed Job or create another cluster generation.
func (w *snapshotWorld) finish(i int, condition batchv1.JobConditionType) {
	w.t.Helper()
	j := w.workerResult(i, condition)
	require.NoError(w.t, w.Client.Status().Update(w.t.Context(), j))
}

func (w *snapshotWorld) workerResult(i int, condition batchv1.JobConditionType) *batchv1.Job {
	w.t.Helper()
	j := w.job(i)
	if condition == "" {
		require.False(w.t, w.policyFixed)
		j.Status.Failed = 1
	} else {
		if condition == batchv1.JobFailed {
			j.Status.Failed = *j.Spec.BackoffLimit + 1
		} else {
			require.True(w.t, w.policyFixed)
			j.Status.Succeeded = 1
			w.record(lifecycle.SnapshotEvent{
				Kind: lifecycle.SnapshotCaptured, CaptureID: "artifact-" + string(j.UID),
				Data: recovery.Data{ClusterUID: w.origins[j.UID].ClusterUID, Epoch: 1},
			})
			w.captures[j.UID] = w.observations[len(w.observations)-1]
		}
		j.Status.Conditions = []batchv1.JobCondition{{
			Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
		}}
	}
	return j
}

func (w *snapshotWorld) setRequest(active bool) {
	w.t.Helper()
	c := w.cluster()
	c.Generation++
	c.Spec.Version = c.Status.CurrentVersion
	if active {
		c.Spec.Version = snapshotDesiredVersion
		if w.scenario.accepted() {
			c.Spec.Upgrade.Requests.Retry = "retry-b"
		}
	}
	ctx := w.t.Context()
	require.NoError(w.t, w.Update(ctx, c))
	if w.scenario.accepted() {
		// An accepted attempt is already published. Confirm the repaired template.
		set := w.set()
		set.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(c.Generation, 10)
		require.NoError(w.t, w.Update(ctx, set))
	}
	w.trigger()
}

// The real manager calls this workload adapter only after the current
// snapshot succeeds. The StatefulSet controller observes the edit later.
func (w *snapshotWorld) publish(ctx context.Context, c *api.OpenBaoCluster) (recon.Result, error) {
	t := w.t
	t.Helper()
	require.False(t, w.scenario.accepted())
	require.NotNil(t, c.Status.OperationLock)
	require.Nil(t, c.Status.Upgrade)
	job := w.expectedJob()
	require.Equal(t, job.UID, w.selected[job.Name], "no delivered success before publication")
	require.Equal(t, w.request.Transition, w.origins[job.UID].Transition)
	if w.published {
		return recon.Result{}, nil
	}
	w.published = true
	set := w.set()
	set.Generation++
	set.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(c.Generation, 10)
	set.Annotations[constants.AnnotationVoterTemplateVersion] = c.Spec.Version
	set.Annotations[constants.AnnotationResolvedMainImage] = snapshotDesiredImage
	set.Spec.Template.Spec.Containers[0].Image = snapshotDesiredImage
	set.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
	require.NoError(t, w.Update(ctx, set))
	w.after(1, "observe target template", func() {
		if w.scenario == restartPrepared {
			// Remove the completed Job between publication and the first
			// observed revision. No live Job can supply the next receipt.
			p := w.cluster().Status.RollingPreparation()
			require.NotNil(t, p)
			require.True(t, p.SnapshotComplete)
			w.cleaned = w.job(0)
			require.Equal(t, string(w.cleaned.UID), p.SnapshotUID)
			require.NoError(t, w.Client.Delete(t.Context(), w.cleaned))
			w.schedule.Restart()
			require.Empty(t, w.selected)
			w.checkReceiptControls()
		}
		live := w.set()
		require.Equal(t, set.Generation, live.Generation)
		require.Nil(t, w.cluster().Status.Upgrade)
		require.False(t, w.released)
		live.Status.UpdateRevision = updatedRaftRevision
		live.Status.UpdatedReplicas = 0
		live.Status.ObservedGeneration = live.Generation
		require.NoError(t, w.Client.Status().Update(t.Context(), live))
		w.trigger()
	})
	return recon.Result{RequeueAfter: 5 * time.Second}, nil
}
