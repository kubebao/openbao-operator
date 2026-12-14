package backup

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

const newerManualTrigger = "newer-manual-request"

func TestBackupScheduleRefreshInvalidatesOlderDecision(t *testing.T) {
	observed := newTestClusterWithBackup("schedule-refresh", "default")
	observed.Status.Initialized = true
	observed.Status.Phase = api.ClusterPhaseRunning
	observed.Status.CurrentVersion = observed.Spec.Version
	observed.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	live := observed.DeepCopy()
	live.Status.Backup.LastHandledManualTrigger = newerManualTrigger
	live.Status.Backup.LastAttemptTime = ptrToTime(time.Now().Truncate(time.Second))
	job := newBackupJobForCluster(observed, testBackupJobName, time.Now().Add(-time.Hour))
	job.Status.Failed = 1
	c := newTestClient(t, live, job)
	manager := newBackupManager(c)
	recorder := events.NewFakeRecorder(10)
	manager.recorder = recorder
	result, err := manager.Reconcile(t.Context(), logr.Discard(), observed)
	require.NoError(t, err)
	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
	require.Equal(t, newerManualTrigger, stored.Status.Backup.LastHandledManualTrigger)
	require.Zero(t, stored.Status.Backup.ConsecutiveFailures)
	require.Empty(t, recorder.Events)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
}

func TestBackupSuccessRequiresObservedProgress(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, change := range []string{"receipt", "deadline", "history"} {
		t.Run(change, func(t *testing.T) {
			stale := newTestClusterWithBackup("success", "default")
			job := newBackupJobForCluster(stale, testBackupJobName, now)
			job.Annotations["openbao.org/backup-key"] = "old.snap"
			job.Status.Succeeded = 1
			reserveTestBackup(stale, job.Name)
			live := stale.DeepCopy()
			switch change {
			case "receipt":
				live.Status.Backup.LastHandledManualTrigger = newerManualTrigger
			case "deadline":
				live.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(time.Hour))
			case "history":
				live.Status.Backup.SuccessfulBackups = 2
			}
			c := newTestClient(t, live, job)
			manager := newBackupManager(c)
			recorder := events.NewFakeRecorder(10)
			manager.recorder = recorder
			result, err := manager.Reconcile(t.Context(), logr.Discard(), stale)
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
			require.True(t, equality.Semantic.DeepEqual(live.Status.Backup, stored.Status.Backup))
			require.Equal(t, live.Status.OperationLock, stored.Status.OperationLock)
			require.Empty(t, recorder.Events)
		})
	}
}

func TestBackupFailureTextMatchesStoredDiagnostic(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"  réseau indisponible\n", "réseau indisponible"},
		{"response \xff at offset 5", "response \uFFFD at offset 5"},
	} {
		status := &api.BackupStatus{}
		setBackupFailure(status, ReasonBackupFailed, tc.raw)
		require.Equal(t, tc.want, status.LastFailureMessage)
		require.True(t, backupFailureMatches(status, ReasonBackupFailed, tc.raw))
		require.False(t, backupFailureMatches(status, ReasonBackupFailed, "other failure"))
	}
}

func TestBackupVerificationFailurePreservesNewerReceipt(t *testing.T) {
	for _, policy := range []string{"Block", "Warn"} {
		t.Run(policy, func(t *testing.T) {
			stale := newTestClusterWithBackup("verification", "default")
			stale.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			stale.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: policy}
			now := time.Now().UTC().Truncate(time.Second)
			reserveTestBackup(stale, backupJobName(stale, now))
			live := stale.DeepCopy()
			live.Status.Backup.LastHandledManualTrigger = newerManualTrigger
			c := newTestClient(t, live)
			manager := newBackupManager(c)
			_, err := manager.applyCreateBackup(t.Context(), logr.Discard(), stale, NewMetrics(stale.Namespace, stale.Name),
				backupObservation{now: now, scheduledTime: now, nextSchedule: now.Add(time.Hour)})
			require.ErrorIs(t, err, errBackupObservationStale)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
			require.True(t, equality.Semantic.DeepEqual(live.Status.Backup, stored.Status.Backup))
			require.NotNil(t, stored.Status.OperationLock)
			require.Equal(t, live.Status.OperationLock.Message, stored.Status.OperationLock.Message)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs))
			require.Empty(t, jobs.Items)
		})
	}
}

func TestBackupCompletionRechecksProgressAfterApply(t *testing.T) {
	for _, tc := range []struct {
		name, reason, audit string
		succeeded, failed   int32
	}{
		{"success", ReasonBackupCompleted, logging.EventBackupJobSucceeded, 1, 0},
		{"failure", ReasonBackupFailed, logging.EventBackupJobFailed, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			observed := newTestClusterWithBackup("readback", "default")
			job := newBackupJobForCluster(observed, testBackupJobName, now)
			job.Annotations["openbao.org/backup-key"] = "completed.snap"
			job.Status.Succeeded, job.Status.Failed = tc.succeeded, tc.failed
			reserveTestBackup(observed, job.Name)
			live := observed.DeepCopy()
			live.Status.Backup.RestoreTest = &api.RestoreTestStatus{LastSuccessTime: ptrToTime(now)}
			c := newTestClient(t, live, job)
			manager := newBackupManager(c)
			recorder := events.NewFakeRecorder(10)
			manager.recorder = recorder
			persist := manager.adminOpsMutator
			manager.WithAdminOpsStatusMutator(func(ctx context.Context, obj *api.OpenBaoCluster,
				mutate func(*api.OpenBaoCluster) error, policy adminops.OwnershipPolicy,
			) error {
				if err := persist(ctx, obj, mutate, policy); err != nil {
					return err
				}
				// The result committed. Read-back also observes a later write.
				obj.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(time.Hour))
				if tc.failed != 0 {
					obj.Status.Backup.ConsecutiveFailures++
				}
				return c.Status().Update(ctx, obj)
			})
			var audits []map[string]any
			logger := funcr.NewJSON(func(line string) {
				var fields map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &fields))
				if fields["event_type"] == tc.audit {
					audits = append(audits, fields)
				}
			}, funcr.Options{})
			result, err := manager.Reconcile(t.Context(), logger, observed)
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			var stored api.OpenBaoCluster
			key := client.ObjectKeyFromObject(live)
			require.NoError(t, c.Get(t.Context(), key, &stored))
			require.NotNil(t, stored.Status.OperationLock)
			require.True(t, equality.Semantic.DeepEqual(live.Status.Backup.RestoreTest, stored.Status.Backup.RestoreTest))
			require.EqualValues(t, tc.succeeded, stored.Status.Backup.SuccessfulBackups)
			require.Len(t, audits, 1)
			require.Equal(t, job.Name, audits[0]["audit_job"])
			if tc.failed != 0 {
				// The audit record describes this failure, even if a later one is visible.
				require.Equal(t, "1", audits[0]["audit_consecutive_failures"])
				require.EqualValues(t, 2, stored.Status.Backup.ConsecutiveFailures)
			}
			expectEventContains(t, recorder, tc.reason, job.Name)

			// A fresh pass releases the lock without repeating the result or its notifications.
			before := stored.Status.Backup.DeepCopy()
			fresh := newBackupManager(c)
			fresh.recorder = recorder
			_, err = fresh.Reconcile(t.Context(), logger, &stored)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, &stored))
			require.Nil(t, stored.Status.OperationLock)
			require.Equal(t, before, stored.Status.Backup)
			require.Len(t, audits, 1)
			require.Empty(t, recorder.Events)
		})
	}
}
