package backup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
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
			assert.Equal(t, tt.wantActive, observation.hasActive)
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
