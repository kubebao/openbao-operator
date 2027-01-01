package rolling

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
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
			next.Publish = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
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
				require.Nil(t, c.Status.Upgrade, "no activation until the publication is confirmed")
			}
			reconcile()
			if tc.complete {
				require.Equal(t, 1, publishes)
				require.NoError(t, mgr.client.Delete(ctx, job))
			} else {
				require.Zero(t, publishes)
				c.Generation++
				c.Spec.Upgrade.PreUpgradeSnapshot = false
				require.NoError(t, mgr.client.Update(ctx, c))
			}
			reconcile()
			if tc.complete {
				require.Equal(t, 2, publishes, "a recorded snapshot survives Job cleanup")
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
			sts.Status.CurrentReplicas--
			require.NoError(t, m.client.Status().Update(ctx, sts))
			_, err = m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			require.NotNil(t, c.Status.OperationLock, "readiness alone cannot prove all voters still use the original revision")
			require.Equal(t, before, c.Status.RollingPreparation())
			sts.Status.CurrentReplicas++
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
			next.Publish = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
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
			next.TargetHash = "updated-default"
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
			require.ErrorIs(t, m.ScheduleSnapshotCleanup(ctx, stale), errPartitionRetry)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(current), current))
			require.Nil(t, current.Spec.TTLSecondsAfterFinished)
		})
	}
}

func TestLegacySnapshotBeforePreparation(t *testing.T) {
	const (
		withdraw         = "withdraw"
		schedule         = "schedule"
		unrelatedReceipt = "unrelated receipt"
	)
	for _, mode := range []string{withdraw, schedule, "opt out", unrelatedReceipt} {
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
				next.Publish = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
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
			case withdraw:
				require.Nil(t, c.Status.OperationLock)
			case schedule:
				require.NotNil(t, c.Status.RollingPreparation())
				require.Equal(t, snapshotJobPrefix(c)+"8", c.Status.RollingPreparation().SnapshotJob)
				require.False(t, published)
			default:
				require.True(t, published)
			}
		})
	}
}

func TestRollingPreparationLegacyRelease(t *testing.T) {
	ctx := t.Context()
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{true: "request withdrawn", false: "snapshot disabled"}[enabled], func(t *testing.T) {
			m, c, _, job := lateRecovery(t, true, false)
			// Older controllers scheduled the retry's snapshot with just
			// the upgrade lock and the failed progress record.
			c.Status.SetRollingPreparation(nil)
			require.NoError(t, m.client.Status().Update(ctx, c))
			c.Generation++
			c.Spec.Upgrade.Requests = nil
			c.Spec.Upgrade.PreUpgradeSnapshot = enabled
			require.NoError(t, m.client.Update(ctx, c))
			reconcile := func() {
				t.Helper()
				_, err := m.Reconcile(ctx, testLogger(), c)
				require.NoError(t, err)
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
			}
			reconcile()
			require.NotNil(t, c.Status.OperationLock)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			reconcile()
			require.NotNil(t, c.Status.OperationLock)
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			reconcile()
			require.Nil(t, c.Status.OperationLock)
			require.NotNil(t, c.Status.Upgrade.Failure)
		})
	}
}

func TestRollingPreparationUntimedLegacy(t *testing.T) {
	ctx := t.Context()
	m, c, _, job := lateRecovery(t, true, true)
	require.NoError(t, m.client.Delete(ctx, job))
	c.Status.SetRollingPreparation(nil)
	c.Status.Upgrade.StartedAt = nil
	require.NoError(t, m.client.Status().Update(ctx, c))
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
	p := c.Status.RollingPreparation()
	require.NotNil(t, p)
	require.NotEmpty(t, p.Attempt)
	require.Equal(t, job.Name, p.SnapshotJob)
	require.Equal(t, string(job.UID), p.SnapshotUID)
	require.NoError(t, m.acceptLateSnapshot(ctx, c))
}

func lateRecovery(t *testing.T, failed, legacy bool) (*Manager, *api.OpenBaoCluster, *appsv1.StatefulSet, *batchv1.Job) {
	t.Helper()
	c := newPreUpgradeSnapshotCluster()
	c.Generation = 2
	c.Spec.Profile = api.ProfileDevelopment
	now := metav1.Now()
	progress := &api.UpgradeProgress{ExecutionID: "accepted", FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version, CurrentPartition: 3, StartedAt: &now}
	if legacy {
		progress.ExecutionID = ""
	}
	if failed {
		progress.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonStepDownTimeout}
		c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "corrected"}
	}
	c.Status.Upgrade = progress
	sts := snapshotVoters(c, 3)
	image := constants.GetOpenBaoImage(c.Spec.Version)
	sts.Annotations[constants.AnnotationResolvedMainImage] = image
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = oldRaftRevision, updatedRaftRevision
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(c), retrySnapshotVoters(c, sts)...)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, c)
	ctx := t.Context()
	_, err := m.acquireUpgradeLock(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.acceptLateSnapshot(ctx, c))
	_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
	require.NoError(t, err)
	require.False(t, ready)
	job := &batchv1.Job{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: m.backupJobName(c)}, job))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	return m, c, sts, job
}

func TestRollingPreparationLegacySnapshot(t *testing.T) {
	ctx := t.Context()
	m, c, _, job := lateRecovery(t, false, true)
	c.Generation++
	c.Spec.Upgrade.PreUpgradeSnapshot = false
	require.NoError(t, m.client.Update(ctx, c))
	require.NoError(t, m.acceptLateSnapshot(ctx, c))
	_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
	require.NoError(t, err)
	require.False(t, ready)
	require.NotNil(t, c.Status.RollingPreparation())
	require.Equal(t, job.Name, c.Status.RollingPreparation().SnapshotJob)
}

func TestRollingPreparationWithdrawRetry(t *testing.T) {
	ctx := t.Context()
	m, c, _, job := lateRecovery(t, true, false)
	c.Generation++
	c.Spec.Upgrade.Requests = nil
	require.NoError(t, m.client.Update(ctx, c))
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.NotNil(t, c.Status.OperationLock)
	require.NotNil(t, c.Status.RollingPreparation())
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
	job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	require.NoError(t, m.client.Status().Update(ctx, job))
	_, err = m.Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Nil(t, c.Status.OperationLock)
	require.NotNil(t, c.Status.Upgrade.Failure)
}

func TestRollingPreparationAnotherCorrection(t *testing.T) {
	ctx := t.Context()
	m, c, sts, job := lateRecovery(t, true, false)
	// Workload stages a second correction before the first voter moves.
	c.Generation++
	c.Spec.Image = "mirror.example/bao:2.4.4"
	require.NoError(t, m.client.Update(ctx, c))
	sts.Spec.Template.Spec.Containers[0].Image = c.Spec.Image
	require.NoError(t, m.client.Update(ctx, sts))
	reconcile := func() {
		t.Helper()
		_, err := m.Reconcile(ctx, testLogger(), c)
		require.NoError(t, err)
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	}
	reconcile()
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
	job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	require.NoError(t, m.client.Status().Update(ctx, job))
	reconcile()
	p := c.Status.RollingPreparation()
	require.NotNil(t, p)
	require.NotEqual(t, job.Name, p.SnapshotJob)
	require.False(t, p.SnapshotComplete)
	require.Empty(t, c.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: p.SnapshotJob}, &batchv1.Job{}))
}

func TestRollingPreparationRetryFailedSnapshot(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{true: "failed upgrade", false: "running upgrade"}[failed], func(t *testing.T) {
			ctx := t.Context()
			m, c, _, job := lateRecovery(t, failed, false)
			reconcile := func() error {
				t.Helper()
				err := m.acceptLateSnapshot(ctx, c)
				if err == nil {
					_, _, err = m.prepareRollingSnapshot(ctx, testLogger(), c)
				}
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
				return err
			}
			c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "before-failure"}
			c.Generation++
			require.NoError(t, m.client.Update(ctx, c))
			require.NoError(t, reconcile())
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			require.ErrorContains(t, reconcile(), "failed")
			c.Generation++
			c.Spec.Backup.Schedule = "0 1 * * *"
			require.NoError(t, m.client.Update(ctx, c))
			require.ErrorContains(t, reconcile(), "failed")
			c.Generation++
			c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "storage-restored"}
			require.NoError(t, m.client.Update(ctx, c))
			require.NoError(t, reconcile())
			p := c.Status.RollingPreparation()
			require.NotNil(t, p)
			require.NotEqual(t, job.Name, p.SnapshotJob)
			require.False(t, p.SnapshotComplete)
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: p.SnapshotJob}, job))
			require.NoError(t, reconcile())
			require.Equal(t, job.Name, c.Status.RollingPreparation().SnapshotJob)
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

func TestLateSnapshotLosesSourceDuringRetry(t *testing.T) {
	for _, kind := range []string{"reserved worker", "worker before reservation", "unbound generation-only worker"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			m, c, sts, job := lateRecovery(t, true, false)
			if kind != "reserved worker" {
				c.Status.SetRollingPreparation(nil)
				require.NoError(t, m.client.Status().Update(ctx, c))
			}
			if kind == "unbound generation-only worker" {
				require.NoError(t, m.client.Delete(ctx, job))
				job.Name, job.ResourceVersion, job.UID = snapshotJobPrefix(c)+"2", "", "old-controller"
				delete(job.Annotations, constants.AnnotationSnapshotTransition)
				job.Spec.ActiveDeadlineSeconds, job.Spec.TTLSecondsAfterFinished = nil, nil
				require.NoError(t, m.client.Create(ctx, job))
			}
			before, err := m.snapshotSource(ctx, c)
			require.NoError(t, err)
			require.NotNil(t, before)
			require.NoError(t, m.client.Update(ctx, portworkload.WithPartition(sts, 2)))
			after, err := m.snapshotSource(ctx, c)
			require.NoError(t, err)
			require.Nil(t, after)

			// A queued transition can already own a different Job at this generation.
			unrelated := job.DeepCopy()
			unrelated.Spec.ActiveDeadlineSeconds = nil
			queued := resumedSnapshotPrefix(c, &api.UpgradeProgress{FromVersion: c.Spec.Version, TargetVersion: "2.5.0"}) + "2"
			unrelated.Name = snapshotJobPrefix(c) + "2"
			if unrelated.Name == job.Name {
				unrelated.Name = queued
			}
			unrelated.UID, unrelated.ResourceVersion = "queued", ""
			unrelated.Annotations[constants.AnnotationSnapshotTransition] = queued
			require.NoError(t, m.client.Create(ctx, unrelated))
			unrelated.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, unrelated))
			prepare := func() bool {
				t.Helper()
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
				name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
				if err != nil {
					require.ErrorIs(t, err, errSnapshotPending)
				}
				require.Empty(t, name)
				require.Empty(t, c.Status.Upgrade.PreUpgradeSnapshotJobName)
				require.NotNil(t, c.Status.Upgrade.Failure)
				require.NotNil(t, c.Status.OperationLock)
				return ready
			}
			require.False(t, prepare(), "do not reset a second voter while an earlier Job runs")
			require.False(t, prepare(), "a restart must still wait for the worker")
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds, "drain even a Pending orphan")
			require.EqualValues(t, 1, *job.Spec.ActiveDeadlineSeconds)
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			if !prepare() {
				require.True(t, prepare(), "retire obsolete work rather than wait for a lost source")
			}
			require.Nil(t, c.Status.RollingPreparation())
			require.NoError(t, m.ScheduleSnapshotCleanup(ctx, c))
			uid := job.UID
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
			require.Equal(t, uid, job.UID)
			require.NotNil(t, job.Spec.TTLSecondsAfterFinished, "retire the obsolete Job even without a receipt")
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(unrelated), unrelated))
			require.Nil(t, unrelated.Spec.TTLSecondsAfterFinished)
			require.Nil(t, unrelated.Spec.ActiveDeadlineSeconds)
		})
	}
}

// An old controller could mark the generation-only name before recording a
// receipt. Only the exact transition may put a deadline on that worker.
func TestLostSnapshotMatchesOnlyItsOwnTransition(t *testing.T) {
	ctx := t.Context()
	m, c, _, scoped := lateRecovery(t, true, false)
	c.Status.SetRollingPreparation(nil)
	require.NoError(t, m.client.Status().Update(ctx, c))
	old := scoped.DeepCopy()
	old.UID, old.ResourceVersion, old.Name = "legacy-job", "", snapshotJobPrefix(c)+"2"
	old.Spec.ActiveDeadlineSeconds = nil
	old.Annotations[constants.AnnotationSnapshotTransition] = "queued"
	require.NoError(t, m.client.Create(ctx, old))

	// A queued worker at the generation-only name must not hide this
	// transition's scoped Job, even when both workers are still running.
	require.ErrorIs(t, m.retireLostSnapshot(ctx, c, nil), errSnapshotPending)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(scoped), scoped))
	require.NotNil(t, scoped.Spec.ActiveDeadlineSeconds)
	require.EqualValues(t, 1, *scoped.Spec.ActiveDeadlineSeconds)
	require.NotNil(t, scoped.Spec.TTLSecondsAfterFinished)
	require.NoError(t, m.client.Delete(ctx, scoped))
	require.NoError(t, m.retireLostSnapshot(ctx, c, nil))
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(old), old))
	require.Nil(t, old.Spec.ActiveDeadlineSeconds)
	require.Nil(t, old.Spec.TTLSecondsAfterFinished)

	old.Annotations[constants.AnnotationSnapshotTransition] = scoped.Name
	require.NoError(t, m.client.Update(ctx, old))
	stale := c.DeepCopy()
	stale.Generation--
	require.Error(t, m.retireLostSnapshot(ctx, stale, &api.RollingPreparation{SnapshotJob: old.Name, SnapshotUID: string(old.UID)}))
	require.Error(t, m.retireLostSnapshot(ctx, c, &api.RollingPreparation{SnapshotJob: old.Name, SnapshotUID: "replaced"}))
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(old), old))
	require.Nil(t, old.Spec.ActiveDeadlineSeconds)
	require.ErrorIs(t, m.retireLostSnapshot(ctx, c, nil), errSnapshotPending)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(old), old))
	require.NotNil(t, old.Spec.ActiveDeadlineSeconds)
	require.EqualValues(t, 1, *old.Spec.ActiveDeadlineSeconds)
	require.NotNil(t, old.Spec.TTLSecondsAfterFinished)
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
	next.TargetHash = "first"
	next.Publish = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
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
	original := c.Status.RollingPreparation().DeepCopy()
	require.True(t, original.SnapshotComplete)
	require.NoError(t, m.client.Delete(ctx, job))
	outstanding := sts.DeepCopy()
	next.TargetHash = "resources-edited"
	c.Generation++
	require.NoError(t, m.client.Update(ctx, c))
	_, err = m.WithCandidate(next).Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	read()
	updated := c.Status.RollingPreparation()
	require.NotEmpty(t, updated.Fence)
	require.Equal(t, updated.Fence, sts.Annotations[constants.AnnotationPublicationFence])
	original.Fence, original.TargetHash = updated.Fence, next.TargetHash
	require.Equal(t, original, updated)
	outstanding.Spec.Template.Spec.NodeSelector = map[string]string{"outdated": "true"}
	require.True(t, apierrors.IsConflict(m.client.Update(ctx, outstanding)))
	next.TransitionHash = "different-image"
	require.ErrorIs(t, m.WithCandidate(next).acceptPreparation(ctx, c), errPartitionRetry)
	sts.Spec.Template.Spec.NodeSelector = map[string]string{"published": "true"}
	require.NoError(t, m.client.Update(ctx, sts))
	original.TargetHash, err = portworkload.RollingTarget(sts)
	require.NoError(t, err)
	require.ErrorIs(t, m.refreshProposal(ctx, c, original, "later"), errPartitionRetry)
}
