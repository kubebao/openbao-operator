package backup

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestBackupAttemptReceiptSurvivesControllerRestart(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(map[bool]string{false: "running", true: "completed"}[completed], func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("receipt-restart", "backup-ns")
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "recovery-request"}
			cluster.Status.Backup.LastHandledManualTrigger = "previous-failed-request"
			job := newBackupJobForCluster(cluster, backupJobName(cluster, now), now)
			job.Annotations["openbao.org/backup-key"] = "recovery-snapshot"
			receipt, err := json.Marshal(map[string]any{
				"time": now, "scheduledTime": now, "nextScheduled": now.Add(24 * time.Hour),
				"manualTrigger": "recovery-request",
			})
			require.NoError(t, err)
			job.Annotations["kubebao.org/backup-attempt"] = string(receipt)
			if completed {
				job.Status.Succeeded = 1
			}
			cluster.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(job.Name), AcquiredAt: ptrToTime(now),
			}
			c := newTestClient(t, cluster, job)

			// The Job exists, but its creator stopped before persisting the receipt.
			manager := newBackupManager(c)
			recorder := events.NewFakeRecorder(10)
			manager.recorder = recorder
			_, err = manager.Reconcile(ctx, logr.Discard(), cluster.DeepCopy())
			require.NoError(t, err)
			expectEventContains(t, recorder, "Normal", ReasonBackupManualTriggerAccepted)
			expectEventContains(t, recorder, "Normal", ReasonBackupStarted)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "recovery-request", stored.Status.Backup.LastHandledManualTrigger)
			require.NotNil(t, stored.Status.Backup.LastAttemptTime)
			require.True(t, stored.Status.Backup.LastAttemptTime.Time.Equal(now))
			require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])
			var jobs batchv1.JobList
			require.NoError(t, c.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 1)
			require.Equal(t, job.UID, jobs.Items[0].UID)
		})
	}
}

func TestBackupAttemptReceiptRejectsInvalidOrUnrelatedEvidence(t *testing.T) {
	for _, scenario := range []string{"malformed", "wrong-schedule", "foreign-owner", "different-operation"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("receipt-evidence", "backup-ns")
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending"}
			cluster.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(backupJobName(cluster, now)),
			}
			job := newBackupJobForCluster(cluster, backupJobName(cluster, now), now)
			attempt := testBackupAttempt(now)
			attempt.ManualTrigger = "pending"
			if scenario == "wrong-schedule" {
				attempt.ScheduledTime = now.Add(-time.Hour)
			}
			raw, err := json.Marshal(attempt)
			require.NoError(t, err)
			job.Annotations[backupAttemptAnnotation] = string(raw)
			switch scenario {
			case "malformed":
				job.Annotations[backupAttemptAnnotation] = "invalid-json"
			case "foreign-owner":
				job.OwnerReferences[0].UID = "different-source"
				job.Annotations[constants.AnnotationOpenBaoOwnerUID] = "different-source"
			case "different-operation":
				cluster.Status.OperationLock.Message = "backup job another-job"
			}
			c := newTestClient(t, cluster, job)
			manager := newBackupManager(c)
			if scenario == "different-operation" {
				_, err = manager.recoverBackupAttempt(ctx, logr.Discard(), cluster.DeepCopy(), job)
			} else {
				_, err = manager.Reconcile(ctx, logr.Discard(), cluster.DeepCopy())
			}
			require.Error(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
			require.Empty(t, stored.Status.Backup.LastHandledManualTrigger)
			require.Equal(t, "pending", stored.Annotations[constants.AnnotationTriggerBackup])
			require.NotNil(t, stored.Status.OperationLock)
		})
	}
}

func TestRecordBackupAttemptRejectsStaleSourceOrOperation(t *testing.T) {
	for _, scenario := range []string{"replacement-source", "different-holder", "newer-backup"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			observed := newTestClusterWithBackup("receipt-cas", "backup-ns")
			observed.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(backupJobName(observed, now)),
			}
			stored := observed.DeepCopy()
			stored.Status.Backup.LastHandledManualTrigger = "newer-request"
			switch scenario {
			case "replacement-source":
				stored.UID = "replacement-source"
			case "different-holder":
				stored.Status.OperationLock.Operation = api.ClusterOperationRestore
				stored.Status.OperationLock.Holder = "restore-controller"
			case "newer-backup":
				stored.Status.OperationLock.Message = "backup job a-newer-backup"
			}
			c := newTestClient(t, stored)
			manager := newBackupManager(c)
			update, err := manager.recordBackupAttempt(ctx, observed, backupAttemptReceipt{
				Time: now, ScheduledTime: now, NextScheduled: now.Add(time.Hour), ManualTrigger: "stale-request",
			})
			require.Zero(t, update)
			require.Error(t, err)
			var actual api.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(stored), &actual))
			require.Equal(t, "newer-request", actual.Status.Backup.LastHandledManualTrigger)
		})
	}
}

func TestBackupRecoveryDistinguishesMissingAndMalformedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		terminal, submitting bool
		receipt              *string
	}{
		{name: "active legacy"},
		{name: "active corrupt", receipt: ptr.To("{")},
		{name: "terminal legacy", terminal: true},
		{name: "terminal corrupt", terminal: true, receipt: ptr.To("{")},
		{name: "active empty receipt", receipt: ptr.To("")},
		{name: "terminal empty receipt", terminal: true, receipt: ptr.To("")},
		{name: "observed legacy submission", submitting: true},
		{name: "observed submission with empty receipt", submitting: true, receipt: ptr.To("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newTestClusterWithBackup("due-recovery", "default")
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending"}
			due := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(due)
			job := newBackupJobForCluster(cluster, "backup-due-recovery-20250115-030000", due)
			reserveTestBackup(cluster, job.Name)
			if tc.submitting {
				cluster.Status.ControllerState = &api.ClusterControllerState{Backup: &api.BackupOperationState{JobName: job.Name, Submitting: true}}
				cluster.Status.OperationLock.Message = "submitting backup job " + job.Name
			}
			if tc.receipt != nil {
				job.Annotations["kubebao.org/backup-attempt"] = *tc.receipt
			}
			if tc.terminal {
				job.Status.Failed = 1
			} else {
				job.Status.Active = 1
			}
			c := newTestClient(t, cluster, job)
			var before api.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &before))
			_, err := newBackupManager(c).Reconcile(ctx, logr.Discard(), cluster)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "pending", stored.Annotations[constants.AnnotationTriggerBackup])
			require.Empty(t, stored.Status.Backup.LastHandledManualTrigger)
			if tc.submitting {
				// Observing the owned Job resolves submission even if the receipt is bad.
				require.NotNil(t, stored.Status.OperationLock)
				require.Equal(t, "backup job "+job.Name, stored.Status.OperationLock.Message)
				require.Equal(t, &api.BackupOperationState{JobName: job.Name}, stored.Status.ControllerState.Backup)
			}
			if tc.receipt != nil {
				require.ErrorContains(t, err, "decode backup attempt receipt")
				require.Equal(t, before.Status.Backup, stored.Status.Backup)
				if !tc.submitting {
					require.Equal(t, before.Status.OperationLock, stored.Status.OperationLock)
				}
				return
			}
			require.NoError(t, err)
			require.True(t, stored.Status.Backup.LastAttemptScheduledTime.Equal(ptrToTime(due)))
			require.True(t, stored.Status.Backup.NextScheduledBackup.After(due))
			if tc.terminal {
				require.Nil(t, stored.Status.OperationLock)
				require.EqualValues(t, 1, stored.Status.Backup.ConsecutiveFailures)
			} else {
				require.NotNil(t, stored.Status.OperationLock)
			}
		})
	}
}

func TestSameReceiptPreservesEditedBackupDeadline(t *testing.T) {
	cluster := newTestClusterWithBackup("same-receipt", "default")
	attempt := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	liveDeadline := attempt.Add(75 * time.Minute)
	cluster.Status.OperationLock = &api.OperationLockStatus{
		Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
		Message: backupJobLockMessage(backupJobName(cluster, attempt)),
	}
	cluster.Status.Backup.LastAttemptTime = &metav1.Time{Time: attempt}
	cluster.Status.Backup.LastAttemptScheduledTime = &metav1.Time{Time: attempt}
	cluster.Status.Backup.NextScheduledBackup = &metav1.Time{Time: liveDeadline}
	const request = "same-attempt-request"
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: request}
	c := newTestClient(t, cluster)
	update, err := newBackupManager(c).recordBackupAttempt(t.Context(), cluster, backupAttemptReceipt{
		Time: attempt, ScheduledTime: attempt, NextScheduled: attempt.Add(30 * time.Minute), ManualTrigger: request,
	})
	require.NoError(t, err)
	require.False(t, update.advanced)
	require.True(t, update.manualAccepted)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.True(t, liveDeadline.Equal(cluster.Status.Backup.NextScheduledBackup.Time))
	require.Equal(t, request, cluster.Status.Backup.LastHandledManualTrigger)
}

func TestTerminalBackupPreservesUnacknowledgedRequest(t *testing.T) {
	for _, kind := range []string{"manual-receipt", "scheduled-receipt", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("terminal-request", "default")
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request-B"}
			attempt := testBackupAttempt(now.Add(-time.Minute))
			if kind == "manual-receipt" {
				attempt.ManualTrigger = "request-A"
			}
			job := newBackupJobForCluster(cluster, backupJobName(cluster, attempt.ScheduledTime), attempt.Time)
			job.Status.Succeeded = 1
			job.Annotations["openbao.org/backup-key"] = "snapshot-A"
			if kind != "legacy" {
				stampTestBackupReceipt(t, job, attempt)
			}
			cluster.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(job.Name),
			}
			c := newTestClient(t, cluster, job)
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "request-B", stored.Annotations[constants.AnnotationTriggerBackup])
			require.Equal(t, attempt.ManualTrigger, stored.Status.Backup.LastHandledManualTrigger)
			require.Nil(t, stored.Status.OperationLock)

			// B remains actionable after A finishes; it is not attributed to A.
			_, err = newBackupManager(c).Reconcile(t.Context(), logr.Discard(), &stored)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "request-B", stored.Status.Backup.LastHandledManualTrigger)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 2)
		})
	}
}

func TestBackupFinalizationUsesLockedJob(t *testing.T) {
	for _, scenario := range []string{"missing", "missing-with-legacy-job", "older-than-unrelated-job"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("locked-job", "default")
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "locked-request"}
			cluster.Status.Backup.LastHandledManualTrigger = "previous-request"
			locked := testBackupAttempt(now.Add(-2 * time.Minute))
			locked.ManualTrigger = "locked-request"
			lockedName := backupJobName(cluster, locked.ScheduledTime)
			cluster.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(lockedName),
			}
			other := testBackupAttempt(now.Add(-time.Minute))
			other.ManualTrigger = "unrelated-request"
			job := newBackupJobForCluster(cluster, backupJobName(cluster, other.ScheduledTime), other.Time)
			job.Status.Succeeded = 1
			job.Annotations["openbao.org/backup-key"] = "unrelated-snapshot"
			if scenario != "missing-with-legacy-job" {
				stampTestBackupReceipt(t, job, other)
			}
			objects := []client.Object{cluster, job}
			if scenario == "older-than-unrelated-job" {
				owned := newBackupJobForCluster(cluster, lockedName, locked.Time)
				owned.Status.Succeeded = 1
				owned.Annotations["openbao.org/backup-key"] = "locked-snapshot"
				stampTestBackupReceipt(t, owned, locked)
				objects = append(objects, owned)
			}
			c := newTestClient(t, objects...)
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Nil(t, stored.Status.OperationLock)
			if scenario == "older-than-unrelated-job" {
				require.Equal(t, "locked-request", stored.Status.Backup.LastHandledManualTrigger)
				require.Equal(t, "locked-snapshot", stored.Status.Backup.LastBackupName)
				require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])
			} else {
				require.Equal(t, "previous-request", stored.Status.Backup.LastHandledManualTrigger)
				require.Empty(t, stored.Status.Backup.LastBackupName)
				require.Equal(t, "locked-request", stored.Annotations[constants.AnnotationTriggerBackup])
			}
		})
	}
}

func TestLegacyBackupJobAdvancesOnlyScheduledAttempt(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "scheduled", true: "manual-collision"}[manual], func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("legacy-attempt", "default")
			cluster.Status.Backup.LastHandledManualTrigger = "previous-request"
			observation := backupObservation{
				configured: true, due: true, now: now,
				scheduledTime: now.Add(-time.Hour), nextSchedule: now.Add(time.Hour),
			}
			if manual {
				observation.manualTriggerToken = "new-request"
				cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "new-request"}
			}
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(observation.scheduledTime)
			job := newBackupJobForCluster(cluster, backupJobName(cluster, observation.scheduledTime), observation.scheduledTime)
			job.Status.Succeeded = 1
			c := newTestClient(t, cluster, job)
			manager := newBackupManager(c)
			_, err := manager.applyBackupDecision(t.Context(), logr.Discard(), cluster,
				NewMetrics(cluster.Namespace, cluster.Name), decideBackup(observation))
			require.NoError(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			if manual {
				require.Equal(t, "previous-request", stored.Status.Backup.LastHandledManualTrigger)
				require.Equal(t, "new-request", stored.Annotations[constants.AnnotationTriggerBackup])
			} else {
				require.True(t, observation.nextSchedule.Equal(stored.Status.Backup.NextScheduledBackup.Time))
				require.True(t, observation.scheduledTime.Equal(stored.Status.Backup.LastAttemptScheduledTime.Time))
				require.Equal(t, "previous-request", stored.Status.Backup.LastHandledManualTrigger)
			}
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 1)
			require.Equal(t, job.UID, jobs.Items[0].UID)
		})
	}
}

func stampTestBackupReceipt(t *testing.T, job *batchv1.Job, receipt backupAttemptReceipt) {
	t.Helper()
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	job.Annotations[backupAttemptAnnotation] = string(raw)
}

func TestUnlockedFailureRequiresValidReceiptWhenPresent(t *testing.T) {
	for _, tc := range []struct {
		name, raw       string
		present, reject bool
	}{
		{name: "legacy"},
		{name: "empty", present: true, reject: true},
		{name: "malformed", raw: "{", present: true, reject: true},
		{name: "different scheduled occurrence", raw: `{"time":"2025-01-15T03:00:00Z","scheduledTime":"2025-01-14T03:00:00Z","nextScheduled":"2025-01-16T03:00:00Z"}`, present: true, reject: true},
		{name: "matching", raw: `{"time":"2025-01-15T03:00:00Z","scheduledTime":"2025-01-15T03:00:00Z","nextScheduled":"2025-01-16T03:00:00Z","manualTrigger":"older"}`, present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("projection", "default")
			cluster.Status.Initialized = true
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			now := time.Now().UTC()
			// A persisted occurrence for the 03:00 UTC schedule avoids a schedule write.
			next := now.Truncate(24 * time.Hour).Add(3 * time.Hour)
			if !next.After(now) {
				next = next.Add(24 * time.Hour)
			}
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(next)
			cluster.Status.Backup.LastHandledManualTrigger = "prior"
			job := newBackupJobForCluster(cluster, "backup-projection-20250115-030000", time.Now().UTC().Truncate(time.Second))
			job.Status.Failed = 1
			if tc.present {
				job.Annotations["kubebao.org/backup-attempt"] = tc.raw
			}
			c := &backupCreateRecorder{Client: newTestClient(t, cluster, job)}
			var before api.OpenBaoCluster
			key := client.ObjectKeyFromObject(cluster)
			require.NoError(t, c.Get(t.Context(), key, &before))
			for range 2 {
				m := newBackupManager(c)
				recorder := events.NewFakeRecorder(10)
				m.recorder = recorder
				_, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
				require.NoError(t, c.Get(t.Context(), key, cluster))
				require.Empty(t, c.submitted)
				require.Nil(t, cluster.Status.OperationLock)
				require.Equal(t, "prior", cluster.Status.Backup.LastHandledManualTrigger)
				if tc.reject {
					require.ErrorContains(t, err, "backup attempt receipt")
					require.Equal(t, before.Status.Backup, cluster.Status.Backup)
					require.Empty(t, recorder.Events)
				} else {
					require.NoError(t, err)
					require.EqualValues(t, 1, cluster.Status.Backup.ConsecutiveFailures)
					require.NotNil(t, cluster.Status.Backup.LastFailureTime)
				}
			}
		})
	}
}

func TestInvalidTerminalReceiptBlocksOnlyItsOwnManualRequest(t *testing.T) {
	const (
		first      = "first-request"
		second     = "subsequent"
		mismatched = `{"time":"2025-01-15T03:00:00Z","scheduledTime":"2025-01-14T03:00:00Z","nextScheduled":"2025-01-16T03:00:00Z","manualTrigger":"first-request"}`
	)
	for _, tc := range []struct {
		name, raw string
		unrelated bool
	}{
		{name: first, raw: mismatched},
		{name: second, raw: mismatched, unrelated: true},
		{name: "token before invalid time", raw: `{"manualTrigger":"first-request","time":"invalid"}`},
		{name: "token after invalid time", raw: `{"time":"invalid","manualTrigger":"first-request"}`},
		{name: "wrong timestamp type", raw: `{"nextScheduled":10,"manualTrigger":"first-request"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newTestClusterWithBackup("receipt-hint", "default")
			cluster.Status.Initialized = true
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			token := first
			if tc.unrelated {
				token = second
			}
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: token}
			job := newBackupJobForCluster(cluster, "backup-receipt-hint-20250115-030000", time.Now().UTC().Add(-time.Hour))
			job.Status.Failed = 1
			job.Annotations["kubebao.org/backup-attempt"] = tc.raw
			c := &backupCreateRecorder{Client: newTestClient(t, cluster, job)}
			key := client.ObjectKeyFromObject(cluster)
			require.NoError(t, c.Get(ctx, key, cluster))
			if !tc.unrelated {
				before := cluster.Status.Backup.DeepCopy()
				for range 2 {
					m := newBackupManager(c)
					recorder := events.NewFakeRecorder(10)
					m.recorder = recorder
					_, err := m.Reconcile(ctx, logr.Discard(), cluster)
					require.NoError(t, c.Get(ctx, key, cluster))
					require.ErrorContains(t, err, "backup attempt receipt")
					if tc.name == first {
						require.ErrorContains(t, err, "invalid backup attempt receipt")
					}
					require.Empty(t, c.submitted)
					require.Equal(t, first, cluster.Annotations[constants.AnnotationTriggerBackup])
					require.Equal(t, before, cluster.Status.Backup)
					require.Empty(t, cluster.Status.Backup.LastHandledManualTrigger)
					require.Empty(t, recorder.Events)
					require.Nil(t, cluster.Status.OperationLock)
				}
				// A malformed terminal Job cannot reserve the next request.
				cluster.Annotations[constants.AnnotationTriggerBackup] = second
				require.NoError(t, c.Update(ctx, cluster))
			}
			for range 2 {
				reconcileTerminalBackup(t, c, cluster)
				require.Len(t, c.submitted, 1)
				require.Equal(t, second, cluster.Status.Backup.LastHandledManualTrigger)
			}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}))
		})
	}
}
