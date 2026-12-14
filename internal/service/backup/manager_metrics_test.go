package backup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestSyncBackupStatusMetricsReflectsClusterStatus(t *testing.T) {
	cluster := newTestClusterWithBackup("status-metrics", "backup-ns")
	attemptTime := metav1.NewTime(time.Unix(1700000100, 0))
	successTime := metav1.NewTime(time.Unix(1700000200, 0))
	cluster.Status.Backup = &openbaov1alpha1.BackupStatus{
		ConsecutiveFailures: 3,
		LastAttemptTime:     &attemptTime,
		LastBackupTime:      &successTime,
		LastBackupSize:      4096,
		LastBackupDuration:  "45s",
	}

	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	resetBackupTestState(cluster.Namespace, cluster.Name)
	defer metrics.Clear()

	newBackupManager(newTestClient(t)).syncBackupStatusMetrics(cluster, metrics)

	if got := testutil.ToFloat64(backupConsecutiveFailures.WithLabelValues(cluster.Namespace, cluster.Name)); got != 3 {
		t.Fatalf("backupConsecutiveFailures = %v, want 3", got)
	}
	if got := testutil.ToFloat64(backupLastAttemptTimestamp.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1700000100 {
		t.Fatalf("backupLastAttemptTimestamp = %v, want 1700000100", got)
	}
	if got := testutil.ToFloat64(backupLastSuccessTimestamp.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1700000200 {
		t.Fatalf("backupLastSuccessTimestamp = %v, want 1700000200", got)
	}
	if got := testutil.ToFloat64(backupLastSizeBytes.WithLabelValues(cluster.Namespace, cluster.Name)); got != 4096 {
		t.Fatalf("backupLastSizeBytes = %v, want 4096", got)
	}
	if got := testutil.ToFloat64(backupLastDurationSeconds.WithLabelValues(cluster.Namespace, cluster.Name)); got != 45 {
		t.Fatalf("backupLastDurationSeconds = %v, want 45", got)
	}
}

func TestReconcileOwnedActiveBackupRestoresMetrics(t *testing.T) {
	cluster := newTestClusterWithBackup("owner-recovery-metrics", "backup-ns")
	attemptTime := metav1.NewTime(time.Unix(1700000100, 0))
	successTime := metav1.NewTime(time.Unix(1700000200, 0))
	cluster.Status.Backup = &openbaov1alpha1.BackupStatus{
		ConsecutiveFailures: 2,
		LastAttemptTime:     &attemptTime,
		LastBackupTime:      &successTime,
		LastBackupSize:      4096,
		LastBackupDuration:  "45s",
	}
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup,
		Holder:    backupOperationLockHolder,
	}
	job := newBackupJobForCluster(cluster, "owner-recovery-metrics-active", time.Unix(1700000300, 0))
	cluster.Status.OperationLock.Message = backupJobLockMessage(job.Name)
	job.Status.Active = 1

	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	resetBackupTestState(cluster.Namespace, cluster.Name)
	defer metrics.Clear()

	manager := newBackupManager(newTestClient(t, cluster, job))
	result, err := manager.Reconcile(context.Background(), logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != constants.RequeueShort {
		t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, constants.RequeueShort)
	}

	assertBackupGaugeValue(t, backupState, cluster, 3)
	assertBackupGaugeValue(t, backupInProgress, cluster, 1)
	assertBackupGaugeValue(t, backupConsecutiveFailures, cluster, 2)
	assertBackupGaugeValue(t, backupLastAttemptTimestamp, cluster, 1700000100)
	assertBackupGaugeValue(t, backupLastSuccessTimestamp, cluster, 1700000200)
	assertBackupGaugeValue(t, backupLastSizeBytes, cluster, 4096)
	assertBackupGaugeValue(t, backupLastDurationSeconds, cluster, 45)
}

func assertBackupGaugeValue(
	t *testing.T,
	gauge *prometheus.GaugeVec,
	cluster *openbaov1alpha1.OpenBaoCluster,
	want float64,
) {
	t.Helper()
	if got := testutil.ToFloat64(gauge.WithLabelValues(cluster.Namespace, cluster.Name)); got != want {
		t.Fatalf("backup gauge = %v, want %v", got, want)
	}
}

func TestCollectBackupJobMetricsSnapshotUpdatesMetricsAndDeduplicates(t *testing.T) {
	cluster := newTestClusterWithBackup("snapshot-cluster", "backup-ns")
	succeededAt := time.Unix(1700001000, 0)
	failedAt := time.Unix(1700002000, 0)

	succeeded := newBackupJobForCluster(cluster, "backup-success", time.Unix(1700000900, 0))
	succeeded.Status.Succeeded = 1
	succeeded.Status.CompletionTime = ptrToTime(succeededAt)

	failed := newBackupJobForCluster(cluster, "backup-failed", time.Unix(1700001900, 0))
	failed.Status.Failed = 1
	failed.Status.CompletionTime = ptrToTime(failedAt)

	running := newBackupJobForCluster(cluster, "backup-running", time.Unix(1700003000, 0))
	running.Status.Active = 1

	manager := newBackupManager(newTestClient(t, succeeded, failed, running))
	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	resetBackupTestState(cluster.Namespace, cluster.Name)
	defer metrics.Clear()

	snapshot, err := manager.collectBackupJobMetricsSnapshot(context.Background(), cluster, metrics)
	if err != nil {
		t.Fatalf("collectBackupJobMetricsSnapshot() error = %v", err)
	}

	if !snapshot.inProgress {
		t.Fatal("snapshot.inProgress = false, want true")
	}
	if snapshot.newestSucceeded == nil || snapshot.newestSucceeded.Name != succeeded.Name {
		t.Fatalf("snapshot.newestSucceeded = %#v, want %q", snapshot.newestSucceeded, succeeded.Name)
	}
	if snapshot.newestFailed == nil || snapshot.newestFailed.Name != failed.Name {
		t.Fatalf("snapshot.newestFailed = %#v, want %q", snapshot.newestFailed, failed.Name)
	}
	if got := testutil.ToFloat64(backupSuccessTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1 {
		t.Fatalf("backupSuccessTotal = %v, want 1", got)
	}
	if got := testutil.ToFloat64(backupFailureTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1 {
		t.Fatalf("backupFailureTotal = %v, want 1", got)
	}

	if _, err := manager.collectBackupJobMetricsSnapshot(context.Background(), cluster, metrics); err != nil {
		t.Fatalf("second collectBackupJobMetricsSnapshot() error = %v", err)
	}
	if got := testutil.ToFloat64(backupSuccessTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1 {
		t.Fatalf("backupSuccessTotal after dedupe = %v, want 1", got)
	}
	if got := testutil.ToFloat64(backupFailureTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1 {
		t.Fatalf("backupFailureTotal after dedupe = %v, want 1", got)
	}
}

func TestCollectBackupJobMetricsSnapshotFiltersByBackupType(t *testing.T) {
	cluster := newTestClusterWithBackup("snapshot-type-filter", "backup-ns")
	scheduledCompletedAt := time.Unix(1700001000, 0)

	scheduled := newBackupJobForCluster(cluster, "scheduled-success", time.Unix(1700000900, 0))
	scheduled.Status.Succeeded = 1
	scheduled.Status.CompletionTime = ptrToTime(scheduledCompletedAt)

	preUpgradeSucceeded := newBackupJobForCluster(cluster, "pre-upgrade-success", time.Unix(1700001900, 0))
	preUpgradeSucceeded.Labels[constants.LabelOpenBaoBackupType] = constants.BackupTypePreUpgrade
	preUpgradeSucceeded.Status.Succeeded = 1
	preUpgradeSucceeded.Status.CompletionTime = ptrToTime(time.Unix(1700002000, 0))

	preUpgradeFailed := newBackupJobForCluster(cluster, "pre-upgrade-failure", time.Unix(1700002900, 0))
	preUpgradeFailed.Labels[constants.LabelOpenBaoBackupType] = constants.BackupTypePreUpgrade
	preUpgradeFailed.Status.Failed = 1
	preUpgradeFailed.Status.CompletionTime = ptrToTime(time.Unix(1700003000, 0))

	preUpgradeRunning := newBackupJobForCluster(cluster, "pre-upgrade-running", time.Unix(1700004000, 0))
	preUpgradeRunning.Labels[constants.LabelOpenBaoBackupType] = constants.BackupTypePreUpgrade
	preUpgradeRunning.Status.Active = 1

	manager := newBackupManager(newTestClient(t, scheduled, preUpgradeSucceeded, preUpgradeFailed, preUpgradeRunning))
	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	resetBackupTestState(cluster.Namespace, cluster.Name)
	defer metrics.Clear()

	snapshot, err := manager.collectBackupJobMetricsSnapshot(context.Background(), cluster, metrics)
	if err != nil {
		t.Fatalf("collectBackupJobMetricsSnapshot() error = %v", err)
	}

	if snapshot.inProgress {
		t.Fatal("snapshot.inProgress = true, want false")
	}
	if snapshot.newestSucceeded == nil || snapshot.newestSucceeded.Name != scheduled.Name {
		t.Fatalf("snapshot.newestSucceeded = %#v, want %q", snapshot.newestSucceeded, scheduled.Name)
	}
	if snapshot.newestFailed != nil {
		t.Fatalf("snapshot.newestFailed = %#v, want nil", snapshot.newestFailed)
	}
	if got := testutil.ToFloat64(backupSuccessTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 1 {
		t.Fatalf("backupSuccessTotal = %v, want 1", got)
	}
	if got := testutil.ToFloat64(backupFailureTotal.WithLabelValues(cluster.Namespace, cluster.Name)); got != 0 {
		t.Fatalf("backupFailureTotal = %v, want 0", got)
	}
}

func TestApplyBackupJobSnapshotToMetrics(t *testing.T) {
	successJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0))},
		Status: batchv1.JobStatus{
			CompletionTime: ptrToTime(time.Unix(1700000100, 0)),
		},
	}
	failureJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0))},
		Status: batchv1.JobStatus{
			CompletionTime: ptrToTime(time.Unix(1700000200, 0)),
		},
	}

	tests := []struct {
		name            string
		cluster         *openbaov1alpha1.OpenBaoCluster
		snapshot        backupJobMetricsSnapshot
		wantState       float64
		wantAttemptUnix float64
		wantInProgress  float64
	}{
		{
			name:           "in progress takes priority",
			cluster:        newTestClusterWithBackup("metrics-progress", "backup-ns"),
			snapshot:       backupJobMetricsSnapshot{inProgress: true, newestSucceeded: successJob, newestFailed: failureJob},
			wantState:      3,
			wantInProgress: 1,
		},
		{
			name:            "latest completed failure wins",
			cluster:         newTestClusterWithBackup("metrics-failure", "backup-ns"),
			snapshot:        backupJobMetricsSnapshot{newestSucceeded: successJob, newestFailed: failureJob},
			wantState:       2,
			wantAttemptUnix: 1700000200,
			wantInProgress:  0,
		},
		{
			name: "status fallback uses last backup time",
			cluster: func() *openbaov1alpha1.OpenBaoCluster {
				cluster := newTestClusterWithBackup("metrics-status-success", "backup-ns")
				lastBackup := metav1.NewTime(time.Unix(1700000300, 0))
				cluster.Status.Backup = &openbaov1alpha1.BackupStatus{LastBackupTime: &lastBackup}
				return cluster
			}(),
			snapshot:       backupJobMetricsSnapshot{},
			wantState:      1,
			wantInProgress: 0,
		},
		{
			name: "status fallback uses consecutive failures",
			cluster: func() *openbaov1alpha1.OpenBaoCluster {
				cluster := newTestClusterWithBackup("metrics-status-failure", "backup-ns")
				cluster.Status.Backup = &openbaov1alpha1.BackupStatus{ConsecutiveFailures: 2}
				return cluster
			}(),
			snapshot:       backupJobMetricsSnapshot{},
			wantState:      2,
			wantInProgress: 0,
		},
		{
			name:           "no data resets to none",
			cluster:        newTestClusterWithBackup("metrics-none", "backup-ns"),
			snapshot:       backupJobMetricsSnapshot{},
			wantState:      0,
			wantInProgress: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := NewMetrics(tt.cluster.Namespace, tt.cluster.Name)
			resetBackupTestState(tt.cluster.Namespace, tt.cluster.Name)
			defer metrics.Clear()

			newBackupManager(newTestClient(t)).applyBackupJobSnapshotToMetrics(tt.cluster, metrics, tt.snapshot)

			if got := testutil.ToFloat64(backupState.WithLabelValues(tt.cluster.Namespace, tt.cluster.Name)); got != tt.wantState {
				t.Fatalf("backupState = %v, want %v", got, tt.wantState)
			}
			if got := testutil.ToFloat64(backupInProgress.WithLabelValues(tt.cluster.Namespace, tt.cluster.Name)); got != tt.wantInProgress {
				t.Fatalf("backupInProgress = %v, want %v", got, tt.wantInProgress)
			}
			if tt.wantAttemptUnix != 0 {
				if got := testutil.ToFloat64(backupLastAttemptTimestamp.WithLabelValues(tt.cluster.Namespace, tt.cluster.Name)); got != tt.wantAttemptUnix {
					t.Fatalf("backupLastAttemptTimestamp = %v, want %v", got, tt.wantAttemptUnix)
				}
			}
		})
	}
}

func TestSyncBackupMetricsAndHelperSelection(t *testing.T) {
	t.Run("nil metrics is a no-op", func(t *testing.T) {
		cluster := newTestClusterWithBackup("sync-noop", "backup-ns")
		if err := newBackupManager(newTestClient(t)).syncBackupMetrics(context.Background(), cluster, nil); err != nil {
			t.Fatalf("syncBackupMetrics() error = %v, want nil", err)
		}
	})

	t.Run("list error is wrapped", func(t *testing.T) {
		cluster := newTestClusterWithBackup("sync-error", "backup-ns")
		k8sClient := fake.NewClientBuilder().
			WithScheme(testScheme).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("list failed")
				},
			}).
			Build()

		err := newBackupManager(k8sClient).syncBackupMetrics(context.Background(), cluster, NewMetrics(cluster.Namespace, cluster.Name))
		if err == nil || err.Error() != "failed to list backup jobs for metrics sync: list failed" {
			t.Fatalf("syncBackupMetrics() error = %v, want wrapped list failure", err)
		}
	})

	t.Run("newestBackupJob uses completion time when available", func(t *testing.T) {
		older := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0))},
			Status: batchv1.JobStatus{
				CompletionTime: ptrToTime(time.Unix(1700000050, 0)),
			},
		}
		newerByCreation := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Unix(1700000100, 0))},
		}
		newerByCompletion := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Unix(1699999900, 0))},
			Status: batchv1.JobStatus{
				CompletionTime: ptrToTime(time.Unix(1700000200, 0)),
			},
		}

		if got := newestBackupJob(nil, older); got != older {
			t.Fatal("newestBackupJob(nil, older) did not return older")
		}
		if got := newestBackupJob(older, nil); got != older {
			t.Fatal("newestBackupJob(older, nil) did not return older")
		}
		if got := newestBackupJob(older, newerByCreation); got != newerByCreation {
			t.Fatal("newestBackupJob() did not prefer newer creation timestamp")
		}
		if got := newestBackupJob(newerByCreation, newerByCompletion); got != newerByCompletion {
			t.Fatal("newestBackupJob() did not prefer newer completion timestamp")
		}
		if got := backupJobTimestamp(newerByCompletion); !got.Equal(time.Unix(1700000200, 0)) {
			t.Fatalf("backupJobTimestamp() = %v, want completion time", got)
		}
		if got := backupJobTimestamp(newerByCreation); !got.Equal(time.Unix(1700000100, 0)) {
			t.Fatalf("backupJobTimestamp() = %v, want creation time", got)
		}
		if got := backupJobTimestamp(nil); !got.IsZero() {
			t.Fatalf("backupJobTimestamp(nil) = %v, want zero", got)
		}
	})
}

func TestJobDuration(t *testing.T) {
	t.Run("jobDuration handles missing and invalid timestamps", func(t *testing.T) {
		start := metav1.NewTime(time.Unix(1700000000, 0))
		end := metav1.NewTime(time.Unix(1700000060, 0))

		tests := []struct {
			name   string
			job    *batchv1.Job
			want   time.Duration
			wantOK bool
		}{
			{name: "nil job"},
			{name: "missing start", job: &batchv1.Job{Status: batchv1.JobStatus{CompletionTime: &end}}},
			{name: "missing completion", job: &batchv1.Job{Status: batchv1.JobStatus{StartTime: &start}}},
			{name: "zero duration", job: &batchv1.Job{Status: batchv1.JobStatus{StartTime: &start, CompletionTime: &start}}},
			{name: "negative duration", job: &batchv1.Job{Status: batchv1.JobStatus{StartTime: &end, CompletionTime: &start}}},
			{name: "valid duration", job: &batchv1.Job{Status: batchv1.JobStatus{StartTime: &start, CompletionTime: &end}}, want: time.Minute, wantOK: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, ok := jobDuration(tt.job)
				if got != tt.want || ok != tt.wantOK {
					t.Fatalf("jobDuration() = (%v, %v), want (%v, %v)", got, ok, tt.want, tt.wantOK)
				}
			})
		}
	})
}

func TestBackfillBackupGaugesFromLatestSuccess(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	start := ptrToTime(now)
	completion := ptrToTime(now.Add(2 * time.Minute))
	job := &batchv1.Job{Status: batchv1.JobStatus{StartTime: start, CompletionTime: completion}}

	t.Run("backfills duration without a size report", func(t *testing.T) {
		cluster := newTestClusterWithBackup("backfill-duration", "backup-ns")
		k8sClient := newTestClient(t, cluster)
		manager := newBackupManager(k8sClient)
		metrics := NewMetrics(cluster.Namespace, cluster.Name)
		t.Cleanup(metrics.Clear)

		require.NoError(t, manager.backfillBackupGaugesFromLatestSuccess(t.Context(), cluster, metrics, job))
		assertBackupGaugeValue(t, backupLastSuccessTimestamp, cluster, float64(completion.Unix()))
		assertBackupGaugeValue(t, backupLastDurationSeconds, cluster, 120)
		require.Equal(t, "2m0s", cluster.Status.Backup.LastBackupDuration)
		require.Zero(t, cluster.Status.Backup.LastBackupSize)
	})

	t.Run("backfills stored report after Job cleanup", func(t *testing.T) {
		cluster := newTestClusterWithBackup("backfill-stored-report", "backup-ns")
		cluster.Status.Backup.LatestSnapshot = &openbaov1alpha1.BackupSnapshotSummary{Size: 4096}
		cluster.Status.Backup.LastBackupSize = 1024
		k8sClient := newTestClient(t, cluster)
		manager := newBackupManager(k8sClient)
		metrics := NewMetrics(cluster.Namespace, cluster.Name)
		t.Cleanup(metrics.Clear)

		require.NoError(t, manager.syncBackupMetrics(t.Context(), cluster, metrics))
		assertBackupGaugeValue(t, backupLastSizeBytes, cluster, 4096)

		var persisted openbaov1alpha1.OpenBaoCluster
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cluster), &persisted))
		require.EqualValues(t, 4096, persisted.Status.Backup.LastBackupSize)
	})

	t.Run("patch failure is wrapped when backfill changes status", func(t *testing.T) {
		cluster := newTestClusterWithBackup("backfill-error", "backup-ns")
		k8sClient := fake.NewClientBuilder().
			WithScheme(testScheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
					return errors.New("apply failed")
				},
			}).
			Build()
		manager := newBackupManager(k8sClient)
		metrics := NewMetrics(cluster.Namespace, cluster.Name)
		t.Cleanup(metrics.Clear)

		err := manager.backfillBackupGaugesFromLatestSuccess(t.Context(), cluster, metrics, job)
		require.ErrorContains(t, err, "failed to patch backup status after metrics backfill: failed to apply adminops status")
		require.ErrorContains(t, err, "apply failed")
	})
}

func TestSyncBackupMetricsLeavesUnreportedSizeUnknown(t *testing.T) {
	cluster := newTestClusterWithBackup("metrics-unknown-size", "backup-ns")
	cluster.Spec.Backup.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "backup-creds"}
	job := newBackupJobForCluster(cluster, "backup-no-size-report", time.Now())
	job.Annotations["openbao.org/backup-key"] = "backups/snapshot.snap"
	job.Status.Succeeded = 1

	secretReads := 0
	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, job).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					secretReads++
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	t.Cleanup(metrics.Clear)
	metrics.SetLastSize(8192)

	require.NoError(t, newBackupManager(k8sClient).syncBackupMetrics(t.Context(), cluster, metrics))
	require.Zero(t, secretReads)
	require.Zero(t, cluster.Status.Backup.LastBackupSize)
	require.False(t, backupLastSizeBytes.DeleteLabelValues(cluster.Namespace, cluster.Name), "the previous size metric must be cleared")
}

func TestBackupSizeBackfillUsesLiveClusterAndReport(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		name := "new report on same cluster"
		if replaced {
			name = "same name replacement cluster"
		}
		t.Run(name, func(t *testing.T) {
			observed := newTestClusterWithBackup("backfill-live", "backup-ns")
			observed.Status.Backup.LastBackupName = "observed.snap"
			observed.Status.Backup.LatestSnapshot = &openbaov1alpha1.BackupSnapshotSummary{Size: 4096}
			current := observed.DeepCopy()
			current.Status.Backup.LastBackupName = "current.snap"
			current.Status.Backup.LatestSnapshot.Size = 8192
			if replaced {
				current.UID = "replacement-backup-metrics-uid"
			}

			c := newTestClient(t, current)
			before := observed.DeepCopy()
			metrics := NewMetrics(observed.Namespace, observed.Name)
			t.Cleanup(metrics.Clear)
			err := newBackupManager(c).backfillBackupGaugesFromLatestSuccess(t.Context(), observed, metrics, nil)

			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(current), &stored))
			require.Equal(t, "current.snap", stored.Status.Backup.LastBackupName)
			if replaced {
				require.ErrorContains(t, err, "cluster UID changed")
				require.Equal(t, before, observed)
				require.Equal(t, current.Status.Backup, stored.Status.Backup)
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 8192, stored.Status.Backup.LastBackupSize)
				assertBackupGaugeValue(t, backupLastSizeBytes, current, 8192)
			}
		})
	}
}
