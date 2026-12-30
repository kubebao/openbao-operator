package backup

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestBackupReservationAuthority(t *testing.T) {
	now := time.Date(2026, 1, 1, 2, 3, 4, 0, time.UTC)
	cluster := newTestClusterWithBackup("source", "default")
	job := newBackupJobForCluster(cluster, backupJobName(cluster, now), now)
	run := &api.BackupRetentionRun{
		SourceJobName: job.Name, Generation: cluster.Generation, Key: "snapshot",
		DeadlineAt: metav1.NewTime(now.Add(time.Hour)),
	}
	cluster.Status.Backup.LastBackupName = run.Key

	// Use the persisted strings so the test also checks compatibility with older writers.
	reserved := "backup job " + job.Name
	submitting := "submitting backup job " + job.Name
	for _, tc := range []struct {
		name           string
		message        string
		otherHolder    bool
		otherOperation bool
		observe        bool
		record         bool
	}{
		{name: "reserved", message: reserved, observe: true, record: true},
		{name: "submitting", message: submitting, observe: true},
		{name: "other Job", message: reserved + "-next"},
		{name: "other submission", message: submitting + "-next"},
		{name: "other holder", message: reserved, otherHolder: true},
		{name: "other operation", message: submitting, otherOperation: true},
		{name: "legacy", message: "backup in progress"},
		{name: "empty"},
		{name: "missing name", message: "backup job "},
		{name: "leading space", message: " " + reserved},
		{name: "trailing space", message: submitting + " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := cluster.DeepCopy()
			lock := &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup,
				Holder:    backupOperationLockHolder,
				Message:   tc.message,
			}
			if tc.otherHolder {
				lock.Holder = "another-controller"
			}
			if tc.otherOperation {
				lock.Operation = api.ClusterOperationRestore
			}
			current.Status.OperationLock = lock
			m := newBackupManager(newTestClient(t, current, job))
			jobs, err := m.observeBackupJobs(t.Context(), current)
			require.NoError(t, err)
			require.Equal(t, tc.observe, jobs.operationJob != nil)
			require.Equal(t, tc.record, retentionSubmissionCurrent(current, run, now))

			update, err := m.recordBackupAttempt(t.Context(), current, testBackupAttempt(now))
			if tc.record {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "backup operation changed")
			}
			require.Equal(t, tc.record, update.advanced)
			require.False(t, update.manualAccepted)
		})
	}
}

func TestBackupReservationMessages(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	reserveTestBackup(cluster, "snapshot")
	m := newBackupManager(newTestClient(t, cluster))
	require.Equal(t, "backup job snapshot", cluster.Status.OperationLock.Message)
	require.NoError(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name))
	require.Equal(t, "submitting backup job snapshot", cluster.Status.OperationLock.Message)
	require.NoError(t, m.observeBackupSubmission(t.Context(), cluster, "snapshot"))
	require.Equal(t, "backup job snapshot", cluster.Status.OperationLock.Message)
}

func TestReleaseBackupLockPreservesChangedLegacyMessage(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	reserveTestBackup(cluster, "snapshot")
	cluster.Status.OperationLock.Message = "backup in progress"
	live := cluster.DeepCopy()
	live.Status.OperationLock.Message = "backup in progress on another Job"
	c := newTestClient(t, live)
	err := newBackupManager(c).releaseBackupLock(t.Context(), logr.Discard(), cluster, "test")
	require.ErrorIs(t, err, errBackupOperationChanged)
	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
	require.Equal(t, live.Status.OperationLock, stored.Status.OperationLock)
}

func TestBackupIdentityIsIndependentOfLockDescription(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	c := newTestClient(t, cluster)
	m := newBackupManager(c)
	blocked, err := m.acquireBackupLock(t.Context(), logr.Discard(), cluster, "snapshot")
	require.NoError(t, err)
	require.Nil(t, blocked)
	require.NoError(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name))
	current := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), current))
	current.Status.OperationLock.Message = backupJobLockMessage("unrelated")
	require.NoError(t, c.Status().Update(t.Context(), current))
	require.Error(t, m.observeBackupSubmission(t.Context(), current, "unrelated"))
	require.NoError(t, m.observeBackupSubmission(t.Context(), current, "snapshot"))
	require.ErrorIs(t, m.releaseBackupLock(t.Context(), logr.Discard(), cluster, "stale submitter"), errBackupOperationChanged)
	require.NoError(t, m.releaseBackupLock(t.Context(), logr.Discard(), current, "settled"))
}

func TestBackupChecksGenerationBeforeSubmission(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	reserveTestBackup(cluster, "snapshot")
	current := cluster.DeepCopy()
	current.Generation++
	m := newBackupManager(newTestClient(t, current))
	require.ErrorIs(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name), errBackupObservationStale)
}
