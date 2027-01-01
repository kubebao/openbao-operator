package rolling

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestRollingPreparationProtectsPublication(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
	}{
		{"relax while running", false},
		{"receipt after job cleanup", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 7
			sts := servingSnapshotVoters(c)
			sts.UID = "installed"
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.UID = "original"
			job.Name = snapshotJobPrefix(c) + "7"
			if tc.complete {
				job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			}
			mgr := readySnapshotManager(c, sts, job)
			next := publishedCandidate(t, sts)
			publishes := 0
			next.PublishVoters = func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
				publishes++
				return recon.Result{RequeueAfter: time.Second}, nil
			}
			ctx := t.Context()
			read := func() {
				require.NoError(t, mgr.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
			}
			reconcile := func() {
				read()
				_, err := mgr.WithCandidate(next).Reconcile(ctx, testLogger(), c)
				require.NoError(t, err)
				read()

			}
			reconcile()
			if tc.complete {
				require.Zero(t, publishes)
				require.NotNil(t, c.Status.Upgrade)
				require.NoError(t, mgr.client.Delete(ctx, job))
			} else {
				require.Zero(t, publishes)
				c.Generation++
				c.Spec.Upgrade.PreUpgradeSnapshot = false
				require.NoError(t, mgr.client.Update(ctx, c))
			}
			reconcile()
			if tc.complete {
				require.Equal(t, job.Name, c.Status.Upgrade.PreUpgradeSnapshotJobName, "a recorded snapshot survives Job cleanup")
			} else {
				require.Zero(t, publishes, "a relaxed request cannot remove the accepted protection")
			}
		})
	}
}

func TestRollingPreparationWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newTarget bool
		replaced  bool
	}{
		{name: "withdrawn"},
		{name: "superseded", newTarget: true},
		{name: "replaced snapshot blocks release", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 7
			sts := servingSnapshotVoters(c)
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.Name = snapshotJobPrefix(c) + "7"
			m := readySnapshotManager(c, sts, job)
			ctx := t.Context()
			read := func() { require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c)) }
			read()
			_, err := m.WithCandidate(publishedCandidate(t, sts)).Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			before := c.Status.RollingPreparation().DeepCopy()
			require.NotNil(t, before)
			require.NotNil(t, c.Status.OperationLock)
			c.Spec.Upgrade.PreUpgradeSnapshot = false
			c.Spec.Version = c.Status.CurrentVersion
			if tc.newTarget {
				c.Spec.Version = "2.4.5"
				m = m.WithCandidate(publishedCandidate(t, sts))
			}
			c.Generation++
			require.NoError(t, m.client.Update(ctx, c))
			if tc.replaced {
				require.NoError(t, m.client.Delete(ctx, job))
				job.UID = "replacement-snapshot"
				job.ResourceVersion = ""
				require.NoError(t, m.client.Create(ctx, job))
			}
			_, err = m.Reconcile(ctx, testLogger(), c)
			if tc.replaced {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			read()
			require.Nil(t, c.Status.Upgrade)
			require.NotNil(t, c.Status.OperationLock, "an unfinished backup still owns this reservation")
			before.SnapshotStopping = !tc.replaced
			require.Equal(t, before, c.Status.RollingPreparation())
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(job), job))
			if tc.replaced {
				require.Nil(t, job.Spec.ActiveDeadlineSeconds, "do not cancel an unrelated Job")
				return
			}
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			require.EqualValues(t, 1, *job.Spec.ActiveDeadlineSeconds)
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			sts.Status.UpdatedReplicas--
			require.NoError(t, m.client.Status().Update(ctx, sts))
			_, err = m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			require.NotNil(t, c.Status.OperationLock, "readiness alone cannot prove all voters still use the original revision")
			require.Equal(t, before, c.Status.RollingPreparation())
			sts.Status.UpdatedReplicas++
			require.NoError(t, m.client.Status().Update(ctx, sts))
			_, err = m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			require.Nil(t, c.Status.OperationLock)
			require.Nil(t, c.Status.RollingPreparation())
			require.Nil(t, c.Status.Upgrade, "settling an old recovery point cannot start another upgrade")
		})
	}
}

// A restart can change defaults without changing the generation. Replacing
// a preparation must not spend the previous Job's result on a new target.
func TestRollingPreparationNewTargetAtSameGeneration(t *testing.T) {
	for _, terminal := range []batchv1.JobConditionType{batchv1.JobComplete, batchv1.JobFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 7
			sts := servingSnapshotVoters(c)
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}
			sts.Status.Replicas, sts.Status.CurrentReplicas = c.Spec.Replicas, c.Spec.Replicas
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.Name = snapshotJobPrefix(c) + "7"
			m := readySnapshotManager(c, sts, job)
			next := publishedCandidate(t, sts)
			next.PublishVoters = func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
				t.Fatal("cancelled snapshot authorized publication")
				return recon.Result{}, nil
			}
			ctx := t.Context()
			read := func() { require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c)) }
			reconcile := func() {
				t.Helper()
				read()
				_, err := m.WithCandidate(next).Reconcile(ctx, testLogger(), c)
				require.NoError(t, err)
				read()
			}
			reconcile()
			next.VoterTarget, next.TransitionHash = "updated-default", "updated-default"
			reconcile()
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(job), job))
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: terminal, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			reconcile()
			reconcile()
			p := c.Status.RollingPreparation()
			require.NotNil(t, p)
			require.NotEqual(t, job.Name, p.SnapshotJob)
			require.False(t, p.SnapshotComplete)
			current := &batchv1.Job{}
			require.NoError(t, m.reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: p.SnapshotJob}, current))
			require.Nil(t, current.Spec.TTLSecondsAfterFinished)
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(job), job))
			require.NotNil(t, job.Spec.TTLSecondsAfterFinished, "a superseded Job must free its quota even when the generation stayed the same")
			require.Zero(t, *job.Spec.TTLSecondsAfterFinished)
			// A stale pass may observe a terminal replacement before it has
			// read the replacement's reservation. It cannot expire that Job.
			stale := c.DeepCopy()
			stale.Status.RollingPreparation().SnapshotJob = m.replacementSnapshotName(c, job.Name)
			current.Status = job.Status
			require.NoError(t, m.client.Status().Update(ctx, current))
			require.ErrorIs(t, m.stopOrExpireSnapshotJobs(ctx, stale), errRolloutRetry)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(current), current))
			require.Nil(t, current.Spec.TTLSecondsAfterFinished)
		})
	}
}

func TestLegacySnapshotBeforePreparation(t *testing.T) {
	const (
		withdraw         = "withdraw"
		waitForRetry     = "waiting for retry"
		schedule         = "schedule"
		unrelatedReceipt = "unrelated receipt"
	)
	for _, mode := range []string{withdraw, waitForRetry, schedule, "opt out", unrelatedReceipt} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 8
			c.Status.OperationLock = heldUpgradeLock()
			sts := servingSnapshotVoters(c)
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.Name = snapshotJobPrefix(c) + "7"
			switch mode {
			case withdraw:
				c.Spec.Version = c.Status.CurrentVersion
				c.Spec.Upgrade = nil
			case waitForRetry:
				c.Status.Upgrade = &api.UpgradeProgress{
					FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version,
					Failure: &api.ControllerErrorStatus{Reason: "PodNotReady"},
				}
			case schedule:
				c.Spec.Backup.Schedule = "0 12 * * *"
			case "opt out":
				c.Spec.Upgrade.PreUpgradeSnapshot = false
			case unrelatedReceipt:
				c.Spec.Backup.Schedule = "30 13 * * *"
			}
			objects := []client.Object{sts, job}
			if mode == unrelatedReceipt {
				j := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}})
				j.UID = "another"
				j.Name = snapshotJobPrefix(c) + "8"
				objects = append(objects, j)
			}
			m := readySnapshotManager(c, objects...)
			published := false
			if mode != withdraw {
				next := publishedCandidate(t, sts)
				next.PublishVoters = func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
					published = true
					return recon.Result{RequeueAfter: time.Second}, nil
				}
				m = m.WithCandidate(next)
			}
			reconcile := func() {
				t.Helper()
				require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
				_, err := m.Reconcile(ctx, testLogger(), c)
				require.NoError(t, err)
				require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
			}
			for range 2 {
				reconcile()
				require.NotNil(t, c.Status.OperationLock, "the old job has not settled")
				require.False(t, published, "do not change the workload while the previous worker is active")
				jobs := &batchv1.JobList{}
				require.NoError(t, m.client.List(ctx, jobs, client.InNamespace(c.Namespace)))
				require.Len(t, jobs.Items, len(objects)-1, "no second snapshot while the old job can still run")
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
				require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			}
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			reconcile()
			switch mode {
			case withdraw, waitForRetry:
				require.Nil(t, c.Status.OperationLock)
			case schedule:
				require.NotNil(t, c.Status.RollingPreparation())
				require.Equal(t, snapshotJobPrefix(c)+"8", c.Status.RollingPreparation().SnapshotJob)
				require.False(t, published)
			default:
				require.NotNil(t, c.Status.Upgrade)
				require.False(t, published)
			}
		})
	}
}

func TestNoWorkerWithoutAcceptedSnapshot(t *testing.T) {
	ctx := t.Context()
	for _, released := range []bool{false, true} {
		t.Run(map[bool]string{false: "no reservation", true: "reservation released"}[released], func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 3
			c.Status.OperationLock = heldUpgradeLock()
			sts := servingSnapshotVoters(c)
			m := readySnapshotManager(c, sts)
			if released {
				m = m.WithCandidate(publishedCandidate(t, sts))
				require.NoError(t, m.acceptPreparation(ctx, c))
				live := &api.OpenBaoCluster{}
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), live))
				live.Status.OperationLock = nil
				require.NoError(t, m.client.Status().Update(ctx, live))
			}
			_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
			require.Error(t, err)
			require.False(t, ready)
			_, _, err = m.reconcileRollingSnapshotJob(ctx, testLogger(), c, c.Status.RollingPreparation())
			require.Error(t, err)
			var jobs batchv1.JobList
			require.NoError(t, m.reader.List(ctx, &jobs, client.InNamespace(c.Namespace)))
			require.Empty(t, jobs.Items)
		})
	}
}

func TestRefreshBeforePublicationFencesOutstandingWrite(t *testing.T) {
	ctx := t.Context()
	c := newPreUpgradeSnapshotCluster()
	c.Generation = 7
	sts := servingSnapshotVoters(c)
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}
	job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}})
	job.Name = snapshotJobPrefix(c) + "7"
	m := readySnapshotManager(c, sts, job)
	next := publishedCandidate(t, sts)
	next.TransitionHash = "transition"
	next.VoterTarget = "first"
	next.PublishVoters = func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
		return recon.Result{RequeueAfter: time.Second}, nil
	}
	read := func() {
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	}
	read()
	_, err := m.WithCandidate(next).Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	read()
	original := c.Status.Upgrade.Inputs.DeepCopy()
	require.Equal(t, string(job.UID), original.SnapshotUID)
	require.NoError(t, m.client.Delete(ctx, job))
	outstanding := sts.DeepCopy()
	next.VoterTarget = "resources-edited"
	c.Generation++
	require.NoError(t, m.client.Update(ctx, c))
	_, err = m.WithCandidate(next).Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	read()
	updated := c.Status.Upgrade.Inputs
	require.NotEmpty(t, updated.VoterFence)
	require.Equal(t, updated.VoterFence, sts.Annotations[constants.AnnotationPublicationFence])
	original.VoterFence, original.VoterTarget = updated.VoterFence, next.VoterTarget
	require.Equal(t, original, updated)
	outstanding.Spec.Template.Spec.NodeSelector = map[string]string{"outdated": "true"}
	require.True(t, apierrors.IsConflict(m.client.Update(ctx, outstanding)))
	next.TransitionHash = "different-image"
	require.False(t, m.WithCandidate(next).sameTransition(c))
	sts.Spec.Template.Spec.NodeSelector = map[string]string{"published": "true"}
	require.NoError(t, m.client.Update(ctx, sts))
	original.VoterTarget, err = portworkload.RollingTarget(sts)
	require.NoError(t, err)
	require.ErrorIs(t, m.refreshProposal(ctx, c, original, "later"), errRolloutRetry)
}
