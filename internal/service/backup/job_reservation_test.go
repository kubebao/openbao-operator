package backup

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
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
	require.NoError(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name, ""))
	require.Equal(t, "submitting backup job snapshot", cluster.Status.OperationLock.Message)
	require.NoError(t, m.markBackupJobObserved(t.Context(), cluster, "snapshot"))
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

func TestReleaseBackupLockPreservesRenewedSubmission(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	reserveTestBackup(cluster, "snapshot")
	cluster.Status.OperationLock.Message = backupSubmissionMessage("snapshot")
	now := time.Now().Truncate(time.Second)
	cluster.Status.OperationLock.RenewedAt = ptrToTime(now.Add(-backupSubmissionGrace))
	live := cluster.DeepCopy()
	live.Status.OperationLock.RenewedAt = ptrToTime(now)
	c := newTestClient(t, live)
	err := newBackupManager(c).releaseBackupLock(t.Context(), logr.Discard(), cluster, "expired submission")
	require.ErrorIs(t, err, errBackupOperationChanged)
	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
	require.True(t, live.Status.OperationLock.RenewedAt.Equal(stored.Status.OperationLock.RenewedAt))
}

func TestBackupIdentityIsIndependentOfLockDescription(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	c := newTestClient(t, cluster)
	m := newBackupManager(c)
	require.NoError(t, m.reserveBackupJob(t.Context(), cluster, "snapshot"))
	require.Equal(t, &api.BackupOperationState{JobName: "snapshot"}, cluster.Status.ControllerState.Backup)
	require.NoError(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name, ""))
	current := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), current))
	current.Status.OperationLock.Message = backupJobLockMessage("unrelated")
	require.NoError(t, c.Status().Update(t.Context(), current))
	require.Error(t, m.markBackupJobObserved(t.Context(), current, "unrelated"))
	require.NoError(t, m.markBackupJobObserved(t.Context(), current, "snapshot"))
	require.ErrorIs(t, m.releaseBackupLock(t.Context(), logr.Discard(), cluster, "stale submitter"), errBackupOperationChanged)
	require.NoError(t, m.releaseBackupLock(t.Context(), logr.Discard(), current, "settled"))
}

func TestBackupChecksGenerationBeforeSubmission(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	reserveTestBackup(cluster, "snapshot")
	current := cluster.DeepCopy()
	current.Generation++
	m := newBackupManager(newTestClient(t, current))
	require.ErrorIs(t, m.markBackupSubmission(t.Context(), cluster, "snapshot", cluster.Name, ""), errBackupObservationStale)
}

func TestBackupExecutorVerificationFailurePolicy(t *testing.T) {
	for _, policy := range []string{"Block", "Warn"} {
		t.Run(policy, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: policy}
			reserveTestBackup(cluster, testBackupJobName)
			c := newTestClient(t, cluster)

			// A missing verifier must record the same diagnostic under both policies.
			err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), cluster,
				testBackupJobName, testBackupAttempt(time.Now()))
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, constants.ReasonBackupExecutorImageVerificationFailed, stored.Status.Backup.LastFailureReason)
			require.Contains(t, stored.Status.Backup.LastFailureMessage, "image verifier is required")
			require.NotNil(t, stored.Status.Backup.LastFailureTime)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs))
			if policy == "Block" {
				require.ErrorContains(t, err, "policy=Block")
				require.Empty(t, jobs.Items)
				require.True(t, backupJobReserved(&stored, testBackupJobName))
				return
			}
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			require.Equal(t, cluster.Spec.Backup.Image, jobs.Items[0].Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestBackupVerificationFailurePreservesReplacementStatus(t *testing.T) {
	for _, policy := range []string{"Block", "Warn"} {
		t.Run(policy, func(t *testing.T) {
			original := newTestClusterWithBackup("source", "test")
			original.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			original.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: policy}
			original.Status.Backup.LastBackupName = "original.snap"
			reserveTestBackup(original, testBackupJobName)
			replacement := newTestClusterWithBackup(original.Name, original.Namespace)
			replacement.UID = "replacement"
			replacement.Status.Backup.LastBackupName = "replacement.snap"
			c := newTestClient(t, replacement)

			// A missing verifier fails during Job preparation, before submission.
			err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), original,
				testBackupJobName, testBackupAttempt(time.Now()))
			require.Error(t, err)
			require.Empty(t, original.Status.Backup.LastFailureReason, "do not publish a rejected result to the caller")
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(replacement), &stored))
			require.Equal(t, replacement.Status.Backup, stored.Status.Backup)
		})
	}
}

func TestBackupSubmissionRequiresSameReservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		lock *api.OperationLockStatus
	}{
		{name: "released"},
		{name: "other backup", lock: &api.OperationLockStatus{
			Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder, Message: backupJobLockMessage("other"),
		}},
		{name: "already submitting", lock: &api.OperationLockStatus{
			Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
			Message: backupSubmissionPrefix + testBackupJobName,
		}},
		{name: "restore", lock: &api.OperationLockStatus{
			Operation: api.ClusterOperationRestore, Holder: "openbaorestore/recovery",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := newTestClusterWithBackup("reservation", "default")
			live.Status.OperationLock = tc.lock
			earlier := live.DeepCopy()
			reserveTestBackup(earlier, testBackupJobName)
			c := newTestClient(t, live)
			err := newBackupManager(c).markBackupSubmission(t.Context(), earlier, testBackupJobName, earlier.Name, "")
			require.ErrorIs(t, err, errBackupOperationChanged)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), &stored))
			require.Equal(t, tc.lock, stored.Status.OperationLock)
		})
	}
}

func TestRestoreHoldAllowsBackupJobRecovery(t *testing.T) {
	cluster := newTestClusterWithBackup("recovery", "default")
	attempt := testBackupAttempt(time.Now().UTC().Truncate(time.Second))
	attempt.ManualTrigger = "requested"
	cluster.Annotations = map[string]string{
		constants.AnnotationTriggerBackup: attempt.ManualTrigger, constants.AnnotationRestoreHold: "restore",
	}
	job := newBackupJobForCluster(cluster, backupJobName(cluster, attempt.ScheduledTime), attempt.Time)
	job.Annotations["openbao.org/backup-key"] = "stored-snapshot"
	stampTestBackupReceipt(t, job, attempt)
	reserveTestBackup(cluster, job.Name)
	cluster.Status.OperationLock.Message = backupSubmissionPrefix + job.Name
	c := newTestClient(t, cluster, job)
	reconcile := func() {
		t.Helper()
		_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	}
	reconcile()
	require.NotNil(t, cluster.Status.OperationLock)
	require.Equal(t, backupJobLockMessage(job.Name), cluster.Status.OperationLock.Message)
	require.Equal(t, attempt.ManualTrigger, cluster.Status.Backup.LastHandledManualTrigger)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(job), job))
	job.Status.Succeeded = 1
	require.NoError(t, c.Status().Update(t.Context(), job))
	reconcile()
	require.Nil(t, cluster.Status.OperationLock)
	require.Equal(t, "restore", cluster.Annotations[constants.AnnotationRestoreHold])
}

func requireNoRecordedBackupAttempt(t *testing.T, stored *api.OpenBaoCluster, trigger string) {
	t.Helper()
	require.Nil(t, stored.Status.OperationLock)
	if state := stored.Status.ControllerState; state != nil {
		require.Nil(t, state.Backup)
	}
	require.Nil(t, stored.Status.Backup.LastAttemptTime)
	require.Nil(t, stored.Status.Backup.LastAttemptScheduledTime)
	require.Empty(t, stored.Status.Backup.LastHandledManualTrigger)
	require.Equal(t, trigger, stored.Annotations[constants.AnnotationTriggerBackup])
}

func TestManualBackupSubmissionEvents(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(*api.OpenBaoCluster)
	}{
		{name: "accepted"},
		{name: "paused", block: func(live *api.OpenBaoCluster) { live.Spec.Paused = true }},
		{name: "restore-hold", block: func(live *api.OpenBaoCluster) {
			live.Annotations[constants.AnnotationRestoreHold] = "restore"
		}},
		{name: "deleting", block: func(live *api.OpenBaoCluster) {
			live.Finalizers = []string{api.OpenBaoClusterFinalizer}
			live.DeletionTimestamp = ptrToTime(time.Now())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("events-"+tc.name, "default")
			cluster.Status.Initialized = true
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request"}
			live := cluster.DeepCopy()
			if tc.block != nil {
				tc.block(live)
			}
			c := &backupCreateRecorder{Client: newTestClient(t, live)}
			manager := newBackupManager(c)
			recorder := events.NewFakeRecorder(10)
			manager.recorder = recorder
			_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			if tc.block != nil {
				require.Empty(t, c.submitted)
				require.Empty(t, recorder.Events)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				requireNoRecordedBackupAttempt(t, cluster, "request")
				return
			}
			require.Len(t, c.submitted, 1)
			expectEventContains(t, recorder, "Normal", ReasonBackupIdentityConfiguration)
			expectEventContains(t, recorder, "Normal", ReasonBackupJobCreated)
			expectEventContains(t, recorder, "Normal", ReasonBackupManualTriggerAccepted)
			expectEventContains(t, recorder, "Normal", ReasonBackupStarted)
			require.Empty(t, recorder.Events)
		})
	}
}

func TestBackupSubmissionUsesThePreparedManualRequest(t *testing.T) {
	for _, tc := range []struct {
		name, prepared, live string
		wantJob              bool
	}{
		{"same token", "A", "A", true},
		{"replaced token", "A", "B", false},
		{"removed token", "A", "", false},
		{"new request during scheduled work", "", "B", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("intent", "default")
			cluster.Status.Initialized = true
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			if tc.prepared != "" {
				cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: tc.prepared}
			} else {
				cluster.Status.Backup.NextScheduledBackup = ptrToTime(time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC))
			}
			live := cluster.DeepCopy()
			live.Annotations = nil
			if tc.live != "" {
				live.Annotations = map[string]string{constants.AnnotationTriggerBackup: tc.live}
			}
			c := &backupCreateRecorder{Client: newTestClient(t, live)}
			m := newBackupManager(c)
			recorder := events.NewFakeRecorder(10)
			m.recorder = recorder
			_, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			if !tc.wantJob {
				require.Empty(t, c.submitted)
				require.Empty(t, recorder.Events)
				requireNoRecordedBackupAttempt(t, cluster, tc.live)
				if tc.live == "" {
					return
				}
				_, err = newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			}
			require.Len(t, c.submitted, 1)
			if tc.prepared == "" {
				require.Equal(t, tc.live, cluster.Annotations[constants.AnnotationTriggerBackup])
				require.Empty(t, cluster.Status.Backup.LastHandledManualTrigger)
				return
			}
			require.Equal(t, tc.live, cluster.Status.Backup.LastHandledManualTrigger)
			require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
		})
	}
}

func TestBackupSubmissionRechecksManualRequestOnRetry(t *testing.T) {
	cluster := newTestClusterWithBackup("intent-retry", "default")
	cluster.Status.Initialized = true
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "A"}
	base := newTestClient(t, cluster)
	key := client.ObjectKeyFromObject(cluster)
	intentWrites := 0
	var firstConflict bool
	c := &backupCreateRecorder{Client: interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, resource string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			data, err := patch.Data(obj)
			require.NoError(t, err)
			var update api.OpenBaoCluster
			require.NoError(t, json.Unmarshal(data, &update))
			state := update.Status.ControllerState
			if state == nil || state.Backup == nil || !state.Backup.Submitting {
				return c.SubResource(resource).Patch(ctx, obj, patch, opts...)
			}
			intentWrites++
			if intentWrites == 1 {
				// Replace A after the successful check. Forward the original patch.
				var live api.OpenBaoCluster
				require.NoError(t, c.Get(ctx, key, &live))
				require.Equal(t, "A", live.Annotations[constants.AnnotationTriggerBackup])
				require.False(t, live.Status.ControllerState.Backup.Submitting)
				live.Annotations[constants.AnnotationTriggerBackup] = "B"
				require.NoError(t, c.Update(ctx, &live))
			}
			err = c.SubResource(resource).Patch(ctx, obj, patch, opts...)
			if intentWrites == 1 {
				firstConflict = apierrors.IsConflict(err)
			}
			return err
		},
	})}
	m := newBackupManager(c)
	recorder := events.NewFakeRecorder(10)
	m.recorder = recorder
	logger, audits := recordBackupAudits(t)
	result, err := m.Reconcile(t.Context(), logger, cluster)
	require.True(t, firstConflict, "the first intent patch must conflict, reconcile returned %v", err)
	require.Empty(t, c.submitted)
	require.Equal(t, 1, intentWrites)
	require.NoError(t, err)
	require.Equal(t, constants.RequeueStandard, result.RequeueAfter)
	require.Equal(t, 1, audits["OperationLockAcquired"])
	require.Equal(t, 1, audits["OperationLockReleased"])
	require.Empty(t, recorder.Events)
	require.NoError(t, base.Get(t.Context(), key, cluster))
	requireNoRecordedBackupAttempt(t, cluster, "B")
}

func TestBackupJobReadDuringSubmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		creates int
	}{{"before Create", 0}, {"recover receipt after Create", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("job-read", "default")
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending"}
			base := newTestClient(t, cluster)
			c := &backupCreateRecorder{Client: base}
			readFailure := errors.New("Job lookup unavailable")
			reader := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, cached client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*batchv1.Job); ok && len(c.submitted) == tc.creates {
						return readFailure
					}
					return cached.Get(ctx, key, obj, opts...)
				},
			})
			_, err := newBackupManager(c).WithReader(reader).Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorIs(t, err, readFailure)
			require.Len(t, c.submitted, tc.creates)
			key := client.ObjectKeyFromObject(cluster)
			require.NoError(t, base.Get(t.Context(), key, cluster))
			if tc.creates == 0 {
				requireNoRecordedBackupAttempt(t, cluster, "pending")
			} else {
				require.NotNil(t, cluster.Status.OperationLock)
				require.NotNil(t, cluster.Status.ControllerState)
				require.Equal(t, &api.BackupOperationState{JobName: c.submitted[0].Name, Submitting: true}, cluster.Status.ControllerState.Backup)
				require.Equal(t, "pending", cluster.Annotations[constants.AnnotationTriggerBackup])
				require.Empty(t, cluster.Status.Backup.LastHandledManualTrigger)
				require.Nil(t, cluster.Status.Backup.LastAttemptTime)
			}
			_, err = newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Len(t, c.submitted, 1)
			require.NoError(t, base.Get(t.Context(), key, cluster))
			require.Equal(t, "pending", cluster.Status.Backup.LastHandledManualTrigger)
			require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
		})
	}
}

func TestBackupReservationPreservesOtherOperation(t *testing.T) {
	cluster := newTestClusterWithBackup("contention", "default")
	cluster.Status.Initialized = true
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending"}
	live := cluster.DeepCopy()
	live.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore-owner"}
	c := &backupCreateRecorder{Client: newTestClient(t, live)}
	m := newBackupManager(c)
	recorder := events.NewFakeRecorder(10)
	m.recorder = recorder
	logger, audits := recordBackupAudits(t)

	result, err := m.Reconcile(t.Context(), logger, cluster)
	require.NoError(t, err)
	require.Equal(t, constants.RequeueStandard, result.RequeueAfter)
	require.Empty(t, c.submitted)
	require.Equal(t, 1, audits["OperationLockBlocked"])
	require.Zero(t, audits["OperationLockAcquired"])
	require.Zero(t, audits["OperationLockReleased"])
	expectEventContains(t, recorder, "Warning", "OperationLockBlocked", "restore-owner")
	require.Empty(t, recorder.Events)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, live.Status.OperationLock, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.Backup.LastAttemptTime)
	require.Equal(t, "pending", cluster.Annotations[constants.AnnotationTriggerBackup])
}
