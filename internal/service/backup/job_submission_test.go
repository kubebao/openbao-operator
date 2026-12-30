package backup

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestBackupExecutorVerificationFailurePolicy(t *testing.T) {
	for _, policy := range []string{"Block", "Warn"} {
		t.Run(policy, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: policy}
			reserveTestBackup(cluster, testBackupJobName)
			c := newTestClient(t, cluster)

			// A missing verifier must record the same diagnostic under both policies.
			created, err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), cluster,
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
				require.False(t, created)
				require.Empty(t, jobs.Items)
				require.True(t, backupJobReserved(&stored, testBackupJobName))
				return
			}
			require.NoError(t, err)
			require.True(t, created)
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
			_, err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), original,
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
			err := newBackupManager(c).markBackupSubmission(t.Context(), earlier, testBackupJobName, earlier.Name)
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

func TestManualBackupSubmissionEvents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		paused bool
	}{
		{name: "accepted"},
		{name: "paused", paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("events-"+tc.name, "default")
			cluster.Status.Initialized = true
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request"}
			live := cluster.DeepCopy()
			live.Spec.Paused = tc.paused
			manager := newBackupManager(newTestClient(t, live))
			recorder := events.NewFakeRecorder(10)
			manager.recorder = recorder
			_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			if tc.paused {
				require.Empty(t, recorder.Events)
				return
			}
			expectEventContains(t, recorder, "Normal", ReasonBackupIdentityConfiguration)
			expectEventContains(t, recorder, "Normal", ReasonBackupJobCreated)
			expectEventContains(t, recorder, "Normal", ReasonBackupManualTriggerAccepted)
			expectEventContains(t, recorder, "Normal", ReasonBackupStarted)
			require.Empty(t, recorder.Events)
		})
	}
}
