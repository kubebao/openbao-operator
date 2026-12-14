package backup

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func retentionSourcePod(t *testing.T, source *batchv1.Job, mode string) *corev1.Pod {
	t.Helper()
	report := map[string]any{
		"clusterID": "cluster-id", "version": "2.7.0", "size": 512, "digest": "sha256:" + strings.Repeat("a", 64),
	}
	if mode != "" {
		report["retentionMode"] = mode
	}
	data, err := json.Marshal(report)
	require.NoError(t, err)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: source.Name + "-pod", Namespace: source.Namespace,
			Labels:          backupExecutorPodLabels(source),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(source, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec: *source.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: ComponentBackup, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(data)}},
		}}},
	}
}

func TestRetentionExecutorAcrossUpgrade(t *testing.T) {
	const guarded = "retention-guarded-storage"
	for _, tc := range []struct {
		name, provider, mode, wantMode     string
		missing, foreign, mixed, rewritten bool
	}{
		{name: "old GCS executor", provider: "gcs"},
		{name: "old Azure executor", provider: "azure"},
		{name: "unknown mode", provider: "azure", mode: "unknown"},
		{name: "missing report", provider: "gcs", missing: true},
		{name: "unrelated Pod", provider: "gcs", mode: guarded, foreign: true},
		{name: "only the Pod image changed", provider: "gcs", mode: guarded, rewritten: true},
		{name: "inconsistent executor reports", provider: "azure", mode: guarded, mixed: true},
		{name: "GCS mirror", provider: "gcs", mode: guarded, wantMode: guarded},
		{name: "Azure mirror", provider: "azure", mode: guarded, wantMode: guarded},
		{name: "legacy S3", provider: "s3", missing: true, wantMode: "retention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			key := cluster.Status.Backup.LastBackupName
			cluster.Spec.Backup.Target.Provider = tc.provider
			cluster.Spec.Backup.Target.RoleARN = ""
			cluster.Spec.Backup.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "source-storage"}
			image := "mirror.example.org/backup@sha256:" + strings.Repeat("1", 64)
			job, err := BuildJob(cluster, JobOptions{JobName: source.Name, JobType: JobTypeScheduled,
				BackupKey: key, VerifiedExecutorDigest: image})
			require.NoError(t, err)
			source.Spec.Template = job.Spec.Template
			objects := []client.Object{cluster, source}
			if !tc.missing {
				pod := retentionSourcePod(t, source, tc.mode)
				if tc.foreign {
					pod.OwnerReferences[0].UID = "other-uid"
				}
				if tc.rewritten {
					pod.Spec.Containers[0].Image = "mirror.example.org/backup:rewritten"
				}
				objects = append(objects, pod)
			}
			if tc.mixed {
				other := retentionSourcePod(t, source, "")
				other.Name += "-legacy"
				objects = append(objects, other)
			}
			c := newTestClient(t, objects...)
			now := time.Now().UTC()
			require.NoError(t, newBackupManager(c).reserveRetention(t.Context(), cluster, source, now))
			run := cluster.Status.Backup.Retention.Active
			require.NotNil(t, run)
			require.Nil(t, run.SubmittedAt)

			t.Setenv(constants.EnvOperatorBackupImage, "mirror.example.org/backup:current")
			_, err = newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.Equal(t, key, cluster.Status.Backup.LastBackupName)
			status := cluster.Status.Backup.Retention
			worker := &batchv1.Job{}
			getErr := c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}, worker)
			if tc.wantMode == "" {
				require.True(t, apierrors.IsNotFound(getErr), "the operator must skip before submission")
				require.Nil(t, status.Active)
				require.NotNil(t, status.Last)
				require.Equal(t, source.UID, status.Last.SourceJobUID)
				require.Equal(t, api.BackupRetentionSkipped, status.Last.Outcome)
				require.Equal(t, "RetentionModeUnsupported", status.Last.Reason)
				require.Equal(t, status.Last.Reason, status.Conditions[0].Reason)
				require.Nil(t, cluster.Status.OperationLock)
				return
			}
			require.NoError(t, getErr)
			require.NotNil(t, status.Active.SubmittedAt)
			require.NotNil(t, cluster.Status.OperationLock)
			template := worker.Spec.Template.Spec
			require.Equal(t, source.Spec.Template.Spec.ServiceAccountName, template.ServiceAccountName)
			require.Equal(t, image, template.Containers[0].Image)
			require.Contains(t, template.Containers[0].Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: tc.wantMode})
			require.Len(t, template.Volumes, 1)
			require.Equal(t, "source-storage", template.Volumes[0].Secret.SecretName)
		})
	}
}

func TestSnapshotReportRequiresManagedBackupPod(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"missing managed labels", func(p *corev1.Pod) {
			p.Labels = map[string]string{batchv1.JobNameLabel: p.Labels[batchv1.JobNameLabel]}
		}},
		{"missing manager", func(p *corev1.Pod) { delete(p.Labels, constants.LabelAppManagedBy) }},
		{"different cluster", func(p *corev1.Pod) { p.Labels[constants.LabelOpenBaoCluster] = "other" }},
		{"different component", func(p *corev1.Pod) { p.Labels[constants.LabelOpenBaoComponent] = retentionComponent }},
		{"different backup type", func(p *corev1.Pod) {
			p.Labels[constants.LabelOpenBaoBackupType] = constants.BackupTypePreUpgrade
		}},
		{"different instance", func(p *corev1.Pod) { p.Labels[constants.LabelAppInstance] = "other" }},
		{"not a controller", func(p *corev1.Pod) { p.OwnerReferences[0].Controller = nil }},
		{"different owner name", func(p *corev1.Pod) { p.OwnerReferences[0].Name = "another-job" }},
		{"different owner kind", func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "CronJob" }},
		{"different owner version", func(p *corev1.Pod) { p.OwnerReferences[0].APIVersion = "batch/v1beta1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, source := newRetentionSource(t)
			other := retentionSourcePod(t, source, constants.ExecutorModeRetentionGuarded)
			other.Name += "-other"
			tc.change(other)
			m := newBackupManager(newTestClient(t, source, other))
			report, err := m.snapshotReport(t.Context(), source)
			require.NoError(t, err)
			require.Nil(t, report, "an unrelated Pod cannot provide a summary or retention mode")

			// Reject unrelated Pods before handling malformed or conflicting reports.
			good := retentionSourcePod(t, source, constants.ExecutorModeRetentionGuarded)
			good.Labels["example.org/extra"] = "value"
			term := other.Status.ContainerStatuses[0].State.Terminated
			conflict := strings.Replace(term.Message, "cluster-id", "other-id", 1)
			for _, message := range []string{"invalid", conflict} {
				term.Message = message
				m = newBackupManager(newTestClient(t, source, good, other))
				report, err = m.snapshotReport(t.Context(), source)
				require.NoError(t, err)
				require.NotNil(t, report)
				require.Equal(t, "cluster-id", report.ClusterID)
				require.Equal(t, constants.ExecutorModeRetentionGuarded, report.RetentionMode)
			}
		})
	}
}

func TestSnapshotReportRequiresMatchingJobTemplate(t *testing.T) {
	_, source := newRetentionSource(t)
	pod := retentionSourcePod(t, source, constants.ExecutorModeRetentionGuarded)
	delete(source.Spec.Template.Labels, constants.LabelAppManagedBy)
	m := newBackupManager(newTestClient(t, source, pod))
	report, err := m.snapshotReport(t.Context(), source)
	require.NoError(t, err)
	require.Nil(t, report)
}

func TestRetentionMalformedModePreservesSnapshotSummary(t *testing.T) {
	_, source := newRetentionSource(t)
	pod := retentionSourcePod(t, source, "unsupported")
	term := pod.Status.ContainerStatuses[0].State.Terminated
	term.Message = strings.Replace(term.Message, `"unsupported"`, "false", 1)
	m := newBackupManager(newTestClient(t, source, pod))
	summary, err := m.snapshotSummary(t.Context(), source)
	require.NoError(t, err)
	require.NotNil(t, summary)
	require.Equal(t, "cluster-id", summary.ClusterID)
	report, err := m.snapshotReport(t.Context(), source)
	require.NoError(t, err)
	require.Empty(t, report.RetentionMode)
}

func TestRetentionSubmissionRechecksSourceLock(t *testing.T) {
	m, c, cluster, _ := reserveRetentionFixture(t)
	run := cluster.Status.Backup.Retention.Active
	current := cluster.DeepCopy()
	other := backupJobLockMessage("newer-backup")
	current.Status.OperationLock.Message = other
	require.NoError(t, c.Status().Update(t.Context(), current))
	_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.ErrorContains(t, err, "retention submission authority changed")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
	_, err = m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, "SubmissionCanceled", cluster.Status.Backup.Retention.Last.Reason)
	require.Equal(t, other, cluster.Status.OperationLock.Message)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &batchv1.Job{})))
}

func TestRetentionRetriesSourceObservationOnlyBeforeSubmission(t *testing.T) {
	cluster, source := newRetentionSource(t)
	cluster.Spec.Backup.Target.Provider = constants.StorageProviderGCS
	cluster.Spec.Backup.Target.RoleARN = ""
	job, err := BuildJob(cluster, JobOptions{JobName: source.Name, JobType: JobTypeScheduled,
		BackupKey: cluster.Status.Backup.LastBackupName})
	require.NoError(t, err)
	source.Spec.Template = job.Spec.Template
	pod := retentionSourcePod(t, source, constants.ExecutorModeRetentionGuarded)
	c := newTestClient(t, cluster, source, pod)
	m := newBackupManager(c)
	require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now()))
	run := cluster.Status.Backup.Retention.Active
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}
	listErr := errors.New("temporarily unable to list source Pods")
	m.WithReader(interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return listErr
		},
	}))
	_, err = m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.ErrorIs(t, err, listErr)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
	require.NotNil(t, cluster.Status.OperationLock)
	worker := &batchv1.Job{}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, worker)))

	_, err = newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, worker))
	require.NotNil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
	require.NoError(t, c.Delete(t.Context(), pod))
	require.NoError(t, c.Delete(t.Context(), worker))
	_, err = newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.NoError(t, err)
	require.Equal(t, "ExecutionUnknown", cluster.Status.Backup.Retention.Conditions[0].Reason)
	require.NotNil(t, cluster.Status.Backup.Retention.Active)
	require.NotNil(t, cluster.Status.OperationLock)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, worker)))
}
