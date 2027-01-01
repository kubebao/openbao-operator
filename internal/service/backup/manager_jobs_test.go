package backup

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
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

type terminalListOrder struct {
	newestFirst bool
	listed      []string
}

func (order *terminalListOrder) record(base client.WithWatch) *backupCreateRecorder {
	return &backupCreateRecorder{Client: interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if jobs, ok := list.(*batchv1.JobList); ok && len(jobs.Items) >= 2 {
				// For three jobs, put unprocessed C before A and recorded B.
				// Reversing the list would still leave B in the middle.
				slices.SortFunc(jobs.Items, func(a, b batchv1.Job) int { return strings.Compare(a.Name, b.Name) })
				if order.newestFirst {
					last := jobs.Items[len(jobs.Items)-1]
					copy(jobs.Items[1:], jobs.Items)
					jobs.Items[0] = last
				}
				order.listed = nil
				for i := range jobs.Items {
					order.listed = append(order.listed, jobs.Items[i].Name)
				}
			}
			return nil
		},
	})}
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
		var order terminalListOrder
		c := order.record(base)
		recorder := events.NewFakeRecorder(10)
		logger, audits := recordBackupAudits(t)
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
		require.Equal(t, []string{"backup-a", "backup-b"}, order.listed)
		first := cluster.Status.Backup.DeepCopy()
		require.Contains(t, first.LastFailureMessage, "backup-a")
		require.EqualValues(t, 1, first.ConsecutiveFailures)
		require.NotNil(t, first.LastFailureTime)
		for i, wantFirst := range []string{"backup-b", "backup-a"} {
			time.Sleep(time.Second)
			order.newestFirst = i == 0
			order.listed = nil
			check()
			require.Len(t, order.listed, 2)
			require.Equal(t, wantFirst, order.listed[0])
			require.Equal(t, first, cluster.Status.Backup)
			require.Len(t, recorder.Events, 1)
			require.Equal(t, 1, audits[logging.EventBackupJobFailed])
		}
		// Losing the first Job must not reverse the same-second tie break.
		require.NoError(t, base.Delete(ctx, a))
		check()
		require.Equal(t, first, cluster.Status.Backup)
		require.Len(t, recorder.Events, 1)
		require.Equal(t, 1, audits[logging.EventBackupJobFailed])
		// Time takes priority over the name for genuinely later attempts.
		require.NoError(t, base.Create(ctx, failed("backup-c", now.Add(-time.Minute))))
		check()
		require.Contains(t, cluster.Status.Backup.LastFailureMessage, "backup-c")
		require.EqualValues(t, 2, cluster.Status.Backup.ConsecutiveFailures)
		require.Len(t, recorder.Events, 2)
		require.Equal(t, 2, audits[logging.EventBackupJobFailed])
		success := newBackupJobForCluster(cluster, "backup-d", now)
		success.Annotations["openbao.org/backup-key"] = "d.snap"
		success.Status.Succeeded = 1
		require.NoError(t, base.Create(ctx, success))
		check()
		require.Equal(t, "d.snap", cluster.Status.Backup.LastBackupName)
		require.Zero(t, cluster.Status.Backup.ConsecutiveFailures)
		require.Empty(t, cluster.Status.Backup.LastFailedJobUID)
		require.Nil(t, cluster.Status.Backup.LastFailedJobCreationTime)
		require.Empty(t, cluster.Status.Backup.LastFailedJobName)
		require.Equal(t, 2, audits[logging.EventBackupJobFailed])
	})
}

func TestBackupRejectsCorruptScheduledCollisionBeforeReservation(t *testing.T) {
	for _, name := range []string{"backup-terminal-sibling-20000101-030000", "unrelated-failed-job"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(4 * time.Hour)
				ctx := t.Context()
				due := time.Date(2000, 1, 1, 3, 0, 0, 0, time.UTC)
				require.Equal(t, due.Add(time.Hour), time.Now().UTC())
				cluster := newTerminalSiblingCluster()
				cluster.Status.Backup.NextScheduledBackup = ptrToTime(due)
				bad := newBackupJobForCluster(cluster, name, due)
				bad.Status.Failed = 1
				bad.Annotations["kubebao.org/backup-attempt"] = ""
				newer := newBackupJobForCluster(cluster, "newer", due.Add(time.Minute))
				newer.Status.Failed = 1
				base := newTestClient(t, cluster, bad, newer)
				patches := 0
				c := &backupCreateRecorder{Client: interceptor.NewClient(base, interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, resource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if resource == "status" {
							data, err := patch.Data(obj)
							require.NoError(t, err)
							var update api.OpenBaoCluster
							require.NoError(t, json.Unmarshal(data, &update))
							if update.Status.OperationLock != nil {
								patches++
							}
						}
						return c.SubResource(resource).Patch(ctx, obj, patch, opts...)
					},
				})}
				logger, audit := recordBackupAudits(t)
				_, err := newBackupManager(c).Reconcile(ctx, logger, cluster)
				require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				if name == "unrelated-failed-job" {
					require.NoError(t, err)
					require.Equal(t, []client.ObjectKey{{Name: "backup-terminal-sibling-20000101-030000", Namespace: "default"}}, c.submitted)
					require.Positive(t, patches)
					require.Equal(t, 1, audit[logging.EventOperationLockAcquired])
					return
				}
				require.ErrorContains(t, err, "backup attempt receipt")
				assert.Zero(t, patches)
				assert.Zero(t, audit[logging.EventOperationLockAcquired])
				assert.Nil(t, cluster.Status.OperationLock)
				if state := cluster.Status.ControllerState; state != nil {
					assert.Nil(t, state.Backup)
				}
				assert.Empty(t, c.submitted)
				assert.True(t, cluster.Status.Backup.NextScheduledBackup.Equal(ptrToTime(due)))
				assert.Zero(t, cluster.Status.Backup.ConsecutiveFailures)
			})
		})
	}
}

func TestOlderFailedManualReceiptDoesNotReplayNewerFailure(t *testing.T) {
	for _, tc := range []struct {
		name              string
		reverse, recorded bool
	}{
		{name: "A then B", recorded: true},
		{name: "B then A", recorded: true, reverse: true},
		{name: "B still pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkOlderManualFailure(t, tc.reverse, tc.recorded) })
		})
	}
}

func checkOlderManualFailure(t *testing.T, reverse, recorded bool) {
	t.Helper()
	ctx := t.Context()
	cluster := newTerminalSiblingCluster()
	cluster.Status.Backup.NextScheduledBackup = ptrToTime(time.Now().UTC().Add(3 * time.Hour))
	base := newTestClient(t, cluster)
	order := terminalListOrder{newestFirst: reverse}
	c := order.record(base)
	logger, audit := recordBackupAudits(t)
	recorder := events.NewFakeRecorder(20)
	failures := 0
	check := func(token string) {
		t.Helper()
		time.Sleep(time.Second)
		if token != "" {
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: token}
			require.NoError(t, base.Update(ctx, cluster))
		}
		m := newBackupManager(c)
		m.recorder = recorder
		_, err := m.Reconcile(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.Nil(t, cluster.Status.OperationLock)
		require.Empty(t, c.submitted)
		require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
		if token != "" {
			require.Equal(t, token, cluster.Status.Backup.LastHandledManualTrigger)
		}
		for len(recorder.Events) > 0 {
			if strings.HasPrefix(<-recorder.Events, "Warning BackupFailed ") {
				failures++
			}
		}
	}
	add := func(token string) string {
		t.Helper()
		time.Sleep(time.Second)
		at := time.Now().UTC()
		job := newBackupJobForCluster(cluster, "backup-terminal-sibling-"+at.Format("20060102-150405"), at)
		job.Status.Failed = 1
		receipt := testBackupAttempt(at)
		receipt.ManualTrigger = token
		stampTestBackupReceipt(t, job, receipt)
		require.NoError(t, base.Create(ctx, job))
		return job.Name
	}
	first := add("A")
	if recorded {
		check("A")
	}
	second := add("B")
	wantFirst := first
	if reverse {
		wantFirst = second
	}
	if recorded {
		check("B")
		require.EqualValues(t, 2, cluster.Status.Backup.ConsecutiveFailures)
	} else {
		// A newer but unprocessed Job is insufficient to suppress A.
		check("A")
		require.Contains(t, cluster.Status.Backup.LastFailureMessage, first)
		require.EqualValues(t, 1, cluster.Status.Backup.ConsecutiveFailures)
	}
	before := cluster.Status.Backup.DeepCopy()
	before.LastHandledManualTrigger = "A"
	require.Equal(t, int(before.ConsecutiveFailures), failures)
	require.Equal(t, failures, audit[logging.EventBackupJobFailed])
	order.listed = nil
	check("A")
	require.Len(t, order.listed, 2)
	require.Equal(t, wantFirst, order.listed[0])
	assert.Equal(t, before, cluster.Status.Backup)
	check("")
	assert.Contains(t, cluster.Status.Backup.LastFailureMessage, second)
	assert.EqualValues(t, 2, cluster.Status.Backup.ConsecutiveFailures)
	assert.Equal(t, 2, failures)
	assert.Equal(t, 2, audit[logging.EventBackupJobFailed])
	if !recorded {
		// B's failure was counted without recovering its attempt. Deleting B
		// leaves A as both the last recorded attempt and the only listed Job.
		require.NoError(t, base.Delete(ctx, newBackupJobForCluster(cluster, second, time.Now())))
		latest := cluster.Status.Backup.DeepCopy()
		check("")
		require.Equal(t, latest, cluster.Status.Backup)
		require.Equal(t, 2, failures)
		require.Equal(t, 2, audit[logging.EventBackupJobFailed])
		return
	}
	third := add("C")
	// B remains the recorded failure even when C has arrived.
	order.listed = nil
	check("A")
	wantOrder := []string{first, second, third}
	if reverse {
		wantOrder = []string{third, first, second}
	}
	require.Equal(t, wantOrder, order.listed)
	require.Contains(t, cluster.Status.Backup.LastFailureMessage, second)
	require.EqualValues(t, 2, cluster.Status.Backup.ConsecutiveFailures)
	check("C")
	require.Contains(t, cluster.Status.Backup.LastFailureMessage, third)
	require.EqualValues(t, 3, cluster.Status.Backup.ConsecutiveFailures)
	require.Equal(t, 3, failures)
	require.Equal(t, 3, audit[logging.EventBackupJobFailed])

	// C's receipt and failure are durable. Only the acknowledgement can
	// change as each fresh manager sees another pending A or B.
	latest := cluster.Status.Backup.DeepCopy()
	for _, token := range []string{"A", "B", "A", "B"} {
		check(token)
		latest.LastHandledManualTrigger = token
		require.Equal(t, latest, cluster.Status.Backup)
		require.Equal(t, 3, failures)
		require.Equal(t, 3, audit[logging.EventBackupJobFailed])
	}

	// An administrator can delete the latest failed Job first. The older
	// Jobs become the most recent ones without becoming new failures.
	require.NoError(t, base.Delete(ctx, newBackupJobForCluster(cluster, third, time.Now())))
	latest = cluster.Status.Backup.DeepCopy()
	check("")
	require.Equal(t, latest, cluster.Status.Backup)
	check("A")
	latest.LastHandledManualTrigger = "A"
	require.Equal(t, latest, cluster.Status.Backup)
	require.Equal(t, 3, failures)
	require.Equal(t, 3, audit[logging.EventBackupJobFailed])
	fourth := add("D")
	check("D")
	require.Contains(t, cluster.Status.Backup.LastFailureMessage, fourth)
	require.EqualValues(t, 4, cluster.Status.Backup.ConsecutiveFailures)
	require.Equal(t, 4, failures)
}
