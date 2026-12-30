package backup

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
)

func TestBackupWaitsForSupersededSnapshotTermination(t *testing.T) {
	complete := []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	failed := []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	for _, tc := range []struct {
		name    string
		status  batchv1.JobStatus
		blocked bool
	}{
		{"pending", batchv1.JobStatus{}, true},
		{"retry pending", batchv1.JobStatus{Failed: 1}, true},
		{"terminating", batchv1.JobStatus{Failed: 1, Terminating: ptr.To(int32(1)), Conditions: failed}, true},
		{"still active", batchv1.JobStatus{Active: 1, Succeeded: 1, Conditions: complete}, true},
		{"deadline exceeded", batchv1.JobStatus{Conditions: failed}, false},
		{"completed", batchv1.JobStatus{Conditions: complete}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("withdrawn", "default")
			cluster.Generation = 2
			job := backupJobForCluster(cluster, "pre-upgrade-backup-withdrawn-gen1", true)
			job.Spec.ActiveDeadlineSeconds = ptr.To(int64(1))
			job.Spec.TTLSecondsAfterFinished = ptr.To(int32(3600))
			job.Status = tc.status
			m := newBackupManager(newTestClient(t, cluster, job))
			blocked, err := m.hasPreUpgradeBackupJob(t.Context(), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.blocked, blocked)
		})
	}
}

func TestObserveBackupJobs_FiltersByBackupType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		backupType   string
		status       batchv1.JobStatus
		wantActive   bool
		wantTerminal bool
	}{
		{
			name:       "observes active scheduled job",
			backupType: constants.BackupTypeScheduled,
			wantActive: true,
		},
		{
			name:         "observes successful scheduled job",
			backupType:   constants.BackupTypeScheduled,
			status:       batchv1.JobStatus{Succeeded: 1},
			wantTerminal: true,
		},
		{
			name:         "observes failed scheduled job",
			backupType:   constants.BackupTypeScheduled,
			status:       batchv1.JobStatus{Failed: 1},
			wantTerminal: true,
		},
		{
			name:       "ignores active pre-upgrade job",
			backupType: constants.BackupTypePreUpgrade,
		},
		{
			name:       "ignores successful pre-upgrade job",
			backupType: constants.BackupTypePreUpgrade,
			status:     batchv1.JobStatus{Succeeded: 1},
		},
		{
			name:       "ignores failed pre-upgrade job",
			backupType: constants.BackupTypePreUpgrade,
			status:     batchv1.JobStatus{Failed: 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := newTestClusterWithBackup("job-observation", "default")
			job := newBackupJobForCluster(cluster, "observed-job", time.Now().UTC())
			job.Labels[constants.LabelOpenBaoBackupType] = tt.backupType
			job.Status = tt.status
			manager := newBackupManager(newTestClient(t, cluster, job))

			observation, err := manager.observeBackupJobs(context.Background(), cluster)
			require.NoError(t, err)
			assert.Equal(t, tt.wantActive, observation.activeJob != nil)
			if tt.wantTerminal {
				require.NotNil(t, observation.mostRecentTerminal)
				assert.Equal(t, job.Name, observation.mostRecentTerminal.Name)
				return
			}
			assert.Nil(t, observation.mostRecentTerminal)
		})
	}
}

func TestObserveBackupJobs_ReturnsListError(t *testing.T) {
	t.Parallel()

	cluster := newTestClusterWithBackup("job-observation-error", "default")
	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("list failed")
			},
		}).
		Build()

	_, err := newBackupManager(k8sClient).observeBackupJobs(context.Background(), cluster)
	require.EqualError(t, err, "failed to list backup jobs: list failed")
}

func TestBackupTerminalSelectionSurvivesListReordering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cluster := newTerminalSiblingCluster()
		now := time.Now().UTC()
		cluster.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(3 * time.Hour))
		failed := func(name string, at time.Time) *batchv1.Job {
			j := newBackupJobForCluster(cluster, name, at)
			j.Status.Failed = 1
			return j
		}
		a, b := failed("backup-a", now.Add(-time.Hour)), failed("backup-b", now.Add(-time.Hour))
		base := newTestClient(t, cluster, a, b)
		var reverse bool
		var firstListed string
		c := &backupCreateRecorder{Client: interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if jobs, ok := list.(*batchv1.JobList); ok && len(jobs.Items) == 2 {
					if (jobs.Items[0].Name > jobs.Items[1].Name) != reverse {
						jobs.Items[0], jobs.Items[1] = jobs.Items[1], jobs.Items[0]
					}
					firstListed = jobs.Items[0].Name
				}
				return nil
			},
		})}
		recorder := events.NewFakeRecorder(10)
		audits := 0
		logger := funcr.NewJSON(func(line string) {
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &fields))
			if fields["event_type"] == logging.EventBackupJobFailed {
				audits++
			}
		}, funcr.Options{})
		check := func() {
			t.Helper()
			m := newBackupManager(c)
			m.recorder = recorder
			_, err := m.Reconcile(ctx, logger, cluster)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			require.Nil(t, cluster.Status.OperationLock)
			require.Empty(t, c.submitted)
		}
		check()
		require.Equal(t, "backup-a", firstListed)
		first := cluster.Status.Backup.DeepCopy()
		require.Contains(t, first.LastFailureMessage, "backup-a")
		require.EqualValues(t, 1, first.ConsecutiveFailures)
		require.NotNil(t, first.LastFailureTime)
		for i, wantFirst := range []string{"backup-b", "backup-a"} {
			time.Sleep(time.Second)
			reverse = i == 0
			firstListed = ""
			check()
			require.Equal(t, wantFirst, firstListed)
			require.Equal(t, first, cluster.Status.Backup)
			require.Len(t, recorder.Events, 1)
			require.Equal(t, 1, audits)
		}
		// Time takes priority over the name for genuinely later attempts.
		require.NoError(t, base.Create(ctx, failed("backup-c", now.Add(-time.Minute))))
		check()
		require.Contains(t, cluster.Status.Backup.LastFailureMessage, "backup-c")
		require.EqualValues(t, 2, cluster.Status.Backup.ConsecutiveFailures)
		require.Len(t, recorder.Events, 2)
		require.Equal(t, 2, audits)
		success := newBackupJobForCluster(cluster, "backup-d", now)
		success.Annotations["openbao.org/backup-key"] = "d.snap"
		success.Status.Succeeded = 1
		require.NoError(t, base.Create(ctx, success))
		check()
		require.Equal(t, "d.snap", cluster.Status.Backup.LastBackupName)
		require.Zero(t, cluster.Status.Backup.ConsecutiveFailures)
		require.Equal(t, 2, audits)
	})
}
