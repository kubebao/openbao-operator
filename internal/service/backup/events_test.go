package backup

import (
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
)

func expectEventContains(t *testing.T, recorder *events.FakeRecorder, parts ...string) {
	t.Helper()

	select {
	case event := <-recorder.Events:
		for _, part := range parts {
			if !strings.Contains(event, part) {
				t.Fatalf("event %q does not contain %q", event, part)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("expected event, got none")
	}
}

func expectAnyEventContains(t *testing.T, recorder *events.FakeRecorder, attempts int, parts ...string) {
	t.Helper()

	for i := 0; i < attempts; i++ {
		select {
		case event := <-recorder.Events:
			match := true
			for _, part := range parts {
				if !strings.Contains(event, part) {
					match = false
					break
				}
			}
			if match {
				return
			}
		case <-time.After(time.Second):
			t.Fatal("expected event, got none")
		}
	}

	t.Fatalf("did not find event containing %q within %d attempts", strings.Join(parts, ", "), attempts)
}

func TestRecordManualTriggerAccepted_EmitsAcceptedEvent(t *testing.T) {
	t.Parallel()
	cluster := newTestClusterWithBackup("manual-events", "backup-ns")
	const manualTriggerToken = "now"
	cluster.Annotations = map[string]string{"openbao.org/trigger-backup": manualTriggerToken}
	recorder := events.NewFakeRecorder(10)
	manager := newBackupJobManager(newTestClient(t, cluster), recorder)
	manager.recordManualTriggerAccepted(logr.Discard(), cluster, manualTriggerToken)
	expectEventContains(t, recorder, "Normal", ReasonBackupManualTriggerAccepted)
}

func TestProcessBackupJobResult_EmitsCompletedEvent(t *testing.T) {
	t.Parallel()
	cluster := newTestClusterWithBackup("backup-events-success", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	job := managedBackupJobForCluster(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: backupJobName(cluster, scheduled), Namespace: cluster.Namespace,
	}}, cluster)
	job.Annotations["openbao.org/backup-key"] = "test-key-abc"
	job.Status.Succeeded = 1
	recorder := events.NewFakeRecorder(10)
	manager := newBackupJobManager(newTestClient(t, cluster, job), recorder)

	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.True(t, result.statusUpdated)
	expectEventContains(t, recorder, "Normal", ReasonBackupCompleted, job.Name)
}

func TestProcessBackupJobResult_EmitsFailedEvent(t *testing.T) {
	t.Parallel()
	cluster := newTestClusterWithBackup("backup-events-failed", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	job := managedBackupJobForCluster(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: backupJobName(cluster, scheduled), Namespace: cluster.Namespace,
	}}, cluster)
	job.Status.Failed = 1
	recorder := events.NewFakeRecorder(10)
	manager := newBackupJobManager(newTestClient(t, cluster, job), recorder)

	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.True(t, result.statusUpdated)
	expectEventContains(t, recorder, "Warning", ReasonBackupFailed, job.Name)
}

func TestEnsureBackupJob_EmitsIdentityConfigurationEvent(t *testing.T) {
	t.Parallel()
	cluster := newTestClusterWithBackup("backup-identity", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	name := backupJobName(cluster, scheduled)
	reserveTestBackup(cluster, name)
	recorder := events.NewFakeRecorder(10)
	manager := newBackupJobManager(newTestClient(t, cluster), recorder)

	inProgress, err := manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, name, testBackupAttempt(scheduled))
	require.NoError(t, err)
	require.True(t, inProgress)
	expectAnyEventContains(t, recorder, 2, "Normal", ReasonBackupIdentityConfiguration)
	expectAnyEventContains(t, recorder, 2, "Normal", ReasonBackupJobCreated)
}
