//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
)

func newBackupHistoryCluster(t *testing.T) *api.OpenBaoCluster {
	t.Helper()
	cluster := newMinimalClusterObj(newTestNamespace(t), "backup-history")
	// Keep the scheduled occurrence outside the manual backup test.
	schedule := fmt.Sprintf("0 %d * * *", (time.Now().UTC().Hour()+12)%24)
	cluster.Spec.Backup = &api.BackupSchedule{
		Schedule: schedule, JWTAuthRole: "backup", Image: "openbao-backup:dev",
		Target: api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Initialized = true
		status.Phase = api.ClusterPhaseRunning
		status.CurrentVersion = cluster.Spec.Version
	})
	return cluster
}

func TestBackupManagerInitializationPreservesHistory(t *testing.T) {
	stale := newBackupHistoryCluster(t)
	require.Nil(t, stale.Status.Backup)
	current := stale.DeepCopy()
	// The successful Job has expired. Only status retains the result.
	now := metav1.Now()
	persist := adminopsstatus.NewMutator(k8sClient, k8sClient)
	require.NoError(t, persist(ctx, current, func(obj *api.OpenBaoCluster) error {
		obj.Status.Backup = &api.BackupStatus{
			LastHandledManualTrigger: "accepted", LastAttemptTime: &now,
			SuccessfulBackups: 1, LastBackupTime: &now, LastBackupName: "saved.snap",
			RestoreTest: &api.RestoreTestStatus{LastSuccessTime: &now},
		}
		return nil
	}, adminops.RespectOwnership))

	result, err := newIntegrationBackupManager(t).Reconcile(ctx, logr.Discard(), stale)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(current), stale))
	require.Equal(t, current.Status.Backup, stale.Status.Backup)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
}

type backupDiagnosticVerifier struct{}

func (backupDiagnosticVerifier) Verify(context.Context, string, imageverify.VerifyConfig) (string, error) {
	return "", errors.New("registry response: \xff unavailable")
}

func TestBackupManagerVerificationPolicyAfterStatusEncoding(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"Warn", "Block"} {
		t.Run(policy, func(t *testing.T) {
			cluster := newBackupHistoryCluster(t)
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{
				Enabled: true, FailurePolicy: policy, Issuer: "https://issuer.example", Subject: "backup",
			}
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "manual"}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			manager := backup.NewManager(
				newControllerClient(t), k8sScheme, portopenbao.ClientConfig{}, backupDiagnosticVerifier{}, "",
			).WithReader(k8sClient).WithAdminOpsStatusMutator(adminopsstatus.NewMutator(k8sClient, k8sClient))

			_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
			var stored api.OpenBaoCluster
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
			require.NotNil(t, stored.Status.Backup)
			require.Contains(t, stored.Status.Backup.LastFailureMessage, "registry response: \uFFFD unavailable")
			var jobs batchv1.JobList
			require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
			if policy == "Warn" {
				require.NoError(t, err)
				require.Len(t, jobs.Items, 1)
				require.Equal(t, "manual", stored.Status.Backup.LastHandledManualTrigger)
				require.NotContains(t, stored.Annotations, constants.AnnotationTriggerBackup)
			} else {
				require.ErrorContains(t, err, "policy=Block")
				require.Empty(t, jobs.Items)
				require.Empty(t, stored.Status.Backup.LastHandledManualTrigger)
				require.Equal(t, "manual", stored.Annotations[constants.AnnotationTriggerBackup])
				require.Nil(t, stored.Status.OperationLock)
			}
		})
	}
}

func TestBackupManagerStatusRetryPreservesNewerSuccess(t *testing.T) {
	t.Parallel()
	cluster := newBackupHistoryCluster(t)
	key := client.ObjectKeyFromObject(cluster)
	refresh := func() *api.OpenBaoCluster {
		t.Helper()
		current := &api.OpenBaoCluster{}
		require.NoError(t, k8sClient.Get(ctx, key, current))
		return current
	}
	reconcile := func() *api.OpenBaoCluster {
		t.Helper()
		_, err := newIntegrationBackupManager(t).Reconcile(ctx, logr.Discard(), refresh())
		require.NoError(t, err)
		return refresh()
	}
	stale := reconcile() // Persist the schedule before observing the failed Job.
	failed := createCompletedBackupJobForCluster(t, cluster.Namespace, cluster.Name, "failed-backup", "", 0, 1)
	var completed *api.OpenBaoCluster
	writer := conflictOnFirstAdminOpsWrite(t, func() {
		// Commit a later manual backup while the failure write is in flight.
		current := refresh()
		current.Annotations = map[string]string{constants.AnnotationTriggerBackup: "next"}
		require.NoError(t, k8sClient.Update(ctx, current))
		submitted := reconcile()
		require.Equal(t, "next", submitted.Status.Backup.LastHandledManualTrigger)
		var jobs batchv1.JobList
		require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
		require.Len(t, jobs.Items, 2)
		for i := range jobs.Items {
			job := &jobs.Items[i]
			if job.UID != failed.UID {
				job.Status.Succeeded = 1
				require.NoError(t, newControllerClient(t).Status().Update(ctx, job))
			}
		}
		completed = reconcile()
		require.Nil(t, completed.Status.OperationLock)
		require.EqualValues(t, 1, completed.Status.Backup.SuccessfulBackups)
		require.NotEmpty(t, completed.Status.Backup.LastBackupName)
		require.NotNil(t, completed.Status.Backup.LastAttemptTime)
	})

	recorder := events.NewFakeRecorder(10)
	manager := newIntegrationBackupManagerWithClient(t, newControllerClient(t), recorder).
		WithAdminOpsStatusMutator(adminopsstatus.NewMutator(k8sClient, writer))
	result, err := manager.Reconcile(ctx, logr.Discard(), stale)
	require.NoError(t, err)
	require.NotNil(t, completed)
	require.Equal(t, completed.Status.Backup, refresh().Status.Backup)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
	require.Empty(t, recorder.Events)
}
