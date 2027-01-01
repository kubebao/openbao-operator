package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

func newRetentionSource(t *testing.T) (*api.OpenBaoCluster, *batchv1.Job) {
	t.Helper()
	cluster := newTestClusterWithBackup("retention-source", "default")
	cluster.Generation = 1
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Spec.Backup.Retention = &api.BackupRetention{MaxCount: 1}
	cluster.Spec.Backup.Target.RoleARN = "arn:aws:iam::123456789012:role/writer"
	key := GetBackupListPrefix(cluster.Spec.Backup.Target.PathPrefix, cluster.Namespace, cluster.Name) + "2026-10-14T10-00-00Z-aaaaaaaa.snap"
	job, err := BuildJob(cluster, JobOptions{JobName: "source-backup", JobType: JobTypeScheduled, BackupKey: key})
	require.NoError(t, err)
	job.UID = "source-job-uid"
	job.Status.Succeeded = 1
	managedBackupJobForCluster(job, cluster)
	cluster.Status.Backup.LastBackupName = key
	cluster.Status.OperationLock = &api.OperationLockStatus{Holder: backupOperationLockHolder,
		Operation: api.ClusterOperationBackup, Message: fmt.Sprintf("backup job %s", job.Name)}
	return cluster, job
}

func reserveRetentionFixture(t *testing.T) (*Manager, client.Client, *api.OpenBaoCluster, *batchv1.Job) {
	t.Helper()
	cluster, source := newRetentionSource(t)
	c := newTestClient(t, cluster, source)
	m := newBackupManager(c)
	require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now().UTC()))
	require.NotNil(t, cluster.Status.Backup.Retention.Active)
	return m, c, cluster, source
}

func retentionWorkerPod(t *testing.T, job *batchv1.Job, report RetentionReport, running bool) *corev1.Pod {
	t.Helper()
	message, err := json.Marshal(report)
	require.NoError(t, err)
	state := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message)}}
	if running {
		state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	} else if !report.Succeeded {
		state.Terminated.ExitCode = 5
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: job.Namespace,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name,
			UID: job.UID, Controller: ptr.To(true)}}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: retentionComponent, Image: "executor"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: retentionComponent, State: state}}}}
}

func TestRetentionReservationAndRestoreTestCAS(t *testing.T) {
	for _, retentionWins := range []bool{false, true} {
		t.Run(fmt.Sprint(retentionWins), func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			c := newTestClient(t, cluster, source)
			m := newBackupManager(c)
			stale := cluster.DeepCopy()
			expected := stale.Status.Backup.DeepCopy()
			stale.Status.Backup.RestoreTest = &api.RestoreTestStatus{Active: &api.RestoreTestRun{Key: "older.snap", Name: "test"}}
			if retentionWins {
				require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now().UTC()))
				require.ErrorContains(t, m.patchRestoreTestStatus(t.Context(), stale, expected), "retention is active")
			} else {
				require.NoError(t, m.patchRestoreTestStatus(t.Context(), stale, expected))
				require.ErrorContains(t, m.reserveRetention(t.Context(), cluster, source, time.Now().UTC()), "backup changed")
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now().UTC()))
				require.Equal(t, "older.snap", cluster.Status.Backup.Retention.Active.RestoreTestKey)
			}
		})
	}
}

func TestStaleBackupStatusPreservesRetention(t *testing.T) {
	m, c, cluster, _ := reserveRetentionFixture(t)
	stale := cluster.DeepCopy()
	stale.Status.Backup.Retention = nil
	confirmed, patchErr := m.patchBackupProgress(t.Context(), stale, stale.Status.Backup)
	require.NoError(t, patchErr)
	require.True(t, confirmed)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Backup.Retention.Active)
}

func TestRetentionSubmissionRequiresAzureHTTPSForHardenedSources(t *testing.T) {
	for _, tc := range []struct {
		name      string
		profile   api.Profile
		remove    string
		skip      bool
		oldReport bool
	}{
		{name: "legacy Hardened Azure", profile: api.ProfileHardened, remove: "both", skip: true},
		{name: "flag without mode", profile: api.ProfileHardened, remove: constants.EnvExecutorMode, skip: true},
		{name: "mode without flag", profile: api.ProfileHardened, remove: constants.EnvBackupAzureRequireHTTPS, skip: true},
		{name: "Hardened Azure with older retention report", profile: api.ProfileHardened, oldReport: true, skip: true},
		{name: "current Hardened Azure", profile: api.ProfileHardened},
		{name: "Development Azure", profile: api.ProfileDevelopment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Spec.Profile = tc.profile
			cluster.Spec.Backup.Target.Provider = constants.StorageProviderAzure
			cluster.Spec.Backup.Target.Endpoint = "https://writer.blob.core.windows.net"
			cluster.Spec.Backup.Target.Azure = &api.AzureTargetConfig{StorageAccount: "writer"}
			cluster.Spec.Backup.Target.WorkloadIdentity = &api.WorkloadIdentityConfig{PodLabels: map[string]string{"identity": "writer"}}
			cluster.Spec.Backup.Target.RoleARN = ""
			key := cluster.Status.Backup.LastBackupName
			template, err := (&Manager{}).buildPreparedJob(t.Context(), cluster, JobOptions{JobName: source.Name, JobType: JobTypeScheduled, BackupKey: key})
			require.NoError(t, err)
			source.Spec.Template = template.Spec.Template
			executor := &source.Spec.Template.Spec.Containers[0]
			if tc.profile == api.ProfileHardened {
				require.Equal(t, []string{"backup-azure-identity"}, executorModes(executor.Env))
			} else {
				require.Empty(t, executorModes(executor.Env))
			}
			if tc.remove != "" {
				executor.Env = slices.DeleteFunc(executor.Env, func(value corev1.EnvVar) bool {
					return value.Name == tc.remove || (tc.remove == "both" &&
						(value.Name == constants.EnvBackupAzureRequireHTTPS || value.Name == constants.EnvExecutorMode))
				})
			}

			reportedMode := constants.ExecutorModeRetentionGuarded
			if tc.profile == api.ProfileHardened && tc.remove == "" && !tc.oldReport {
				reportedMode = constants.ExecutorModeRetentionAzureIdentity
			}
			c := newTestClient(t, cluster, source, retentionSourcePod(t, source, reportedMode))
			now := time.Now().UTC()
			require.NoError(t, newBackupManager(c).reserveRetention(t.Context(), cluster, source, now))
			run := cluster.Status.Backup.Retention.Active
			require.NotNil(t, run, "the reservation can predate the upgrade")
			worker := &batchv1.Job{}
			workerKey := client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}
			_, err = newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			status := cluster.Status.Backup.Retention
			require.Equal(t, key, cluster.Status.Backup.LastBackupName, "retain the successful snapshot")
			if tc.skip {
				require.True(t, apierrors.IsNotFound(c.Get(t.Context(), workerKey, worker)), "no retention worker was submitted")
				require.Nil(t, status.Active)
				require.NotNil(t, status.Last)
				require.Equal(t, api.BackupRetentionSkipped, status.Last.Outcome)
				reason := "SourceAzureHTTPSRequired"
				if tc.oldReport {
					reason = "RetentionModeUnsupported"
				}
				require.Equal(t, reason, status.Last.Reason)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				require.Nil(t, cluster.Status.OperationLock)
				return
			}
			require.NoError(t, c.Get(t.Context(), workerKey, worker))
			mode := constants.ExecutorModeRetentionGuarded
			if tc.profile == api.ProfileHardened {
				mode = "retention-azure-identity"
			}
			require.Equal(t, []string{mode}, executorModes(worker.Spec.Template.Spec.Containers[0].Env))
			require.NotNil(t, status.Active)
			require.NotNil(t, status.Active.SubmittedAt)
		})
	}
}

func executorModes(env []corev1.EnvVar) []string {
	var modes []string
	for _, v := range env {
		if v.Name == constants.EnvExecutorMode {
			modes = append(modes, v.Value)
		}
	}
	return modes
}

func TestAzureRetentionRechecksSuccessfulWriter(t *testing.T) {
	const connection = "AccountName=writer;AccountKey=Zmlyc3Q="
	for _, tc := range []struct {
		name, replacement string
		submit            bool
	}{
		{"rotated", "AccountName=writer;AccountKey=c2Vjb25k", true},
		{"changed destination", connection + ";BlobEndpoint=https://objects.example.test", false},
		{"lost connection", "", false},
		{"missing Secret", "", false},
		{"legacy executor", connection, false},
		{"changed Pod identity", connection, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Spec.Profile = api.ProfileHardened
			target := &cluster.Spec.Backup.Target
			target.Provider, target.RoleARN, target.Endpoint = constants.StorageProviderAzure, "", ""
			target.Azure = &api.AzureTargetConfig{StorageAccount: "writer"}
			target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "storage"}
			storage := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: cluster.Namespace},
				Data: map[string][]byte{"connectionString": []byte(connection), "accountKey": []byte("Zmlyc3Q=")}}
			key := cluster.Status.Backup.LastBackupName
			template, err := newBackupManager(newTestClient(t, storage)).buildPreparedJob(t.Context(), cluster, JobOptions{
				JobName: source.Name, JobType: JobTypeScheduled, BackupKey: key,
			})
			require.NoError(t, err)
			source.Spec.Template = template.Spec.Template
			mode := constants.ExecutorModeRetentionAzureIdentity
			if tc.name == "legacy executor" {
				mode = constants.ExecutorModeRetentionAzureHTTPS
				container := &source.Spec.Template.Spec.Containers[0]
				container.Env = slices.DeleteFunc(container.Env, func(v corev1.EnvVar) bool {
					return v.Name == constants.EnvBackupAzureIdentity || v.Name == constants.EnvExecutorMode
				})
				container.Env = append(container.Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: constants.ExecutorModeBackupAzureHTTPS})
			}
			pod := retentionSourcePod(t, source, mode)
			if tc.name == "changed Pod identity" {
				pod.Spec.ServiceAccountName = "another-writer"
			}
			c := newTestClient(t, cluster, source, pod, storage)
			now := time.Now().UTC()
			require.NoError(t, newBackupManager(c).reserveRetention(t.Context(), cluster, source, now))
			run := cluster.Status.Backup.Retention.Active
			require.NotNil(t, run)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(storage), storage))
			if tc.name == "missing Secret" {
				require.NoError(t, c.Delete(t.Context(), storage))
			} else {
				storage.Data["connectionString"] = []byte(tc.replacement)
				require.NoError(t, c.Update(t.Context(), storage))
			}
			_, err = newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			require.Equal(t, key, cluster.Status.Backup.LastBackupName)
			worker := &batchv1.Job{}
			err = c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}, worker)
			if tc.submit {
				require.NoError(t, err)
				env := worker.Spec.Template.Spec.Containers[0].Env
				require.Equal(t, []string{constants.ExecutorModeRetentionAzureIdentity}, executorModes(env))
				require.Equal(t, retentionStorageEnv(source.Spec.Template.Spec.Containers[0].Env), retentionStorageEnv(env))
				return
			}
			require.True(t, apierrors.IsNotFound(err))
			require.Nil(t, cluster.Status.Backup.Retention.Active)
			require.NotNil(t, cluster.Status.Backup.Retention.Last)
			require.Equal(t, api.BackupRetentionSkipped, cluster.Status.Backup.Retention.Last.Outcome)
			require.Nil(t, cluster.Status.OperationLock)
		})
	}
}

func newAzureRetentionSource(t *testing.T) (*api.OpenBaoCluster, *batchv1.Job, *corev1.Secret) {
	t.Helper()
	cluster, source := newRetentionSource(t)
	cluster.Spec.Profile = api.ProfileHardened
	cluster.Spec.Backup.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
		PathPrefix:           cluster.Spec.Backup.Target.PathPrefix,
		Azure:                &api.AzureTargetConfig{StorageAccount: "writer"},
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "storage"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: cluster.Namespace},
		Data: map[string][]byte{"accountKey": []byte("Zmlyc3Q=")}}
	template, err := newBackupManager(newTestClient(t, secret)).buildPreparedJob(t.Context(), cluster, JobOptions{
		JobName: source.Name, JobType: JobTypeScheduled, BackupKey: cluster.Status.Backup.LastBackupName,
	})
	require.NoError(t, err)
	source.Spec.Template = template.Spec.Template
	return cluster, source, secret
}

const boundChildAbsent = "bound child absent"

func TestAzureRetentionReadFailureObservesActiveRestoreTest(t *testing.T) {
	for _, entry := range []string{"finalizing backup", "already reserved"} {
		for _, state := range []string{"unbound", "terminal", boundChildAbsent, "child read error", "inactive"} {
			t.Run(entry+"/"+state, func(t *testing.T) {
				checkAzureRetentionReadFailure(t, entry == "already reserved", state, nil)
			})
		}
	}
}

func TestAzureRetentionReadFailurePublishesConfirmedDuration(t *testing.T) {
	for _, elapsed := range []time.Duration{0, 37 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			checkAzureRetentionReadFailure(t, false, "child read error", &elapsed)
		})
	}
}

func checkAzureRetentionReadFailure(t *testing.T, reserved bool, state string, elapsed *time.Duration) {
	t.Helper()
	ctx := t.Context()
	cluster, source, writer := newAzureRetentionSource(t)
	key := cluster.Status.Backup.LastBackupName
	source.CreationTimestamp = metav1.NewTime(time.Now().UTC().Add(-time.Minute))
	pod := retentionSourcePod(t, source, constants.ExecutorModeRetentionAzureIdentity)
	if !reserved {
		cluster.Status.Backup.LastBackupName = ""
	}
	if elapsed != nil && *elapsed > 0 {
		source.Status.StartTime = source.CreationTimestamp.DeepCopy()
		source.Status.CompletionTime = ptrToTime(source.CreationTimestamp.Add(*elapsed))
	}
	reader := newRestoreTestSource("reader")
	cluster.Spec.Backup.RestoreTest = reader.Spec.Backup.RestoreTest
	cluster.Status.Backup.SuccessfulBackups = 1
	cluster.Status.Backup.LatestSnapshot = reader.Status.Backup.LatestSnapshot
	c := newTestClient(t, cluster, source, pod, writer)
	m := newBackupManager(c)
	if elapsed != nil {
		previous := cluster.Status.Backup.DeepCopy()
		previous.LastBackupName = "older-azure-snapshot.snap"
		previous.LastBackupTime = ptrToTime(source.CreationTimestamp.Add(-time.Hour).Truncate(time.Second))
		previous.LastBackupDuration = "11s"
		confirmed, err := m.patchBackupProgress(ctx, cluster, previous)
		require.NoError(t, err)
		require.True(t, confirmed)
		metrics := NewMetrics(cluster.Namespace, cluster.Name)
		t.Cleanup(metrics.Clear)
		metrics.SetLastDuration(11)
		require.Equal(t, []float64{11}, backupDurationSamples(t, cluster))
	}
	protected := ""
	if state != "inactive" {
		// Record the reservation through the status owner so it can also
		// clear the active run when the bound child is absent.
		expected := cluster.Status.Backup.DeepCopy()
		child := reserveAzureTestChild(cluster, state)
		require.NoError(t, m.patchRestoreTestStatus(ctx, cluster, expected))
		protected = child.Spec.Source.Key
		if state != boundChildAbsent {
			require.NoError(t, c.Create(ctx, child))
		}
	}
	if reserved {
		require.NoError(t, m.reserveRetention(ctx, cluster, source, time.Now().UTC()))
	}
	writerErr := errors.New("writer read unavailable")
	childErr := errors.New("child read unavailable")
	m.WithReader(interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *corev1.Secret:
				if k == client.ObjectKeyFromObject(writer) {
					return writerErr
				}
			case *api.OpenBaoRestore:
				if state == "child read error" {
					return childErr
				}
			}
			return c.Get(ctx, k, obj, opts...)
		},
	}))
	_, err := m.Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, writerErr)
	stored := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	status := stored.Status.Backup
	require.Equal(t, key, status.LastBackupName)
	if elapsed != nil {
		require.EqualValues(t, 2, status.SuccessfulBackups)
		if *elapsed == 0 {
			require.Empty(t, status.LastBackupDuration)
			require.Empty(t, backupDurationSamples(t, cluster))
		} else {
			require.Equal(t, elapsed.String(), status.LastBackupDuration)
			require.Equal(t, []float64{elapsed.Seconds()}, backupDurationSamples(t, cluster))
		}
	}
	require.NotNil(t, status.Retention)
	run := status.Retention.Active
	require.NotNil(t, run)
	require.Equal(t, protected, run.RestoreTestKey)
	require.Nil(t, run.SubmittedAt)
	require.True(t, backupJobReserved(stored, source.Name))
	worker := client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}
	require.True(t, apierrors.IsNotFound(c.Get(ctx, worker, &batchv1.Job{})))
	switch state {
	case "unbound":
		require.NotNil(t, status.RestoreTest.Active)
		require.Equal(t, types.UID("child-uid"), status.RestoreTest.Active.UID)
	case "terminal":
		require.NotNil(t, status.RestoreTest.Last)
		require.Equal(t, api.RestoreTestFailed, status.RestoreTest.Last.Outcome)
	case boundChildAbsent:
		require.Nil(t, status.RestoreTest.Active)
		require.NotNil(t, status.RestoreTest.Last)
		require.Equal(t, reasonRestoreTestRequestMissing, status.RestoreTest.Last.Reason)
	case "child read error":
		require.ErrorIs(t, err, childErr)
		require.Empty(t, status.RestoreTest.Active.UID)
	case "inactive":
		require.Nil(t, status.RestoreTest)
		var children api.OpenBaoRestoreList
		require.NoError(t, c.List(ctx, &children))
		require.Empty(t, children.Items)
	}

	// Once the writer can be read, use the same reservation for retention.
	_, err = newBackupManager(c).Reconcile(ctx, logr.Discard(), stored)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, worker, &batchv1.Job{}))
}

func reserveAzureTestChild(cluster *api.OpenBaoCluster, state string) *api.OpenBaoRestore {
	config := cluster.Spec.Backup.RestoreTest
	run := &api.RestoreTestRun{Name: "restore-test", Namespace: config.Namespace, Key: "older.snap"}
	cluster.Status.Backup.RestoreTest = &api.RestoreTestStatus{Active: run}
	child := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Name: run.Name, Namespace: run.Namespace,
		UID: "child-uid", Annotations: restoreTestSourceAnnotations(cluster)}}
	child.Spec.Source.Key = run.Key
	child.Spec.Source.Target = *cluster.Spec.Backup.Target.DeepCopy()
	child.Spec.Source.Target.CredentialsSecretRef = config.CredentialsSecretRef.DeepCopy()
	if state == "terminal" || state == boundChildAbsent {
		run.UID = child.UID
		child.Status.Phase = api.RestorePhaseFailed
	}
	return child
}

func TestAzureRetentionChecksSuccessfulPodBinding(t *testing.T) {
	_, source, _ := newAzureRetentionSource(t)
	for _, change := range []string{"defaults", "wrong mode", "duplicate mode", "duplicate identity",
		"wrong Secret", "duplicate volume", "projected keys", "duplicate mount", "subpath", "shadowed key"} {
		t.Run(change, func(t *testing.T) {
			pod := retentionSourcePod(t, source, constants.ExecutorModeRetentionAzureIdentity)
			writer := &pod.Spec.Containers[0]
			vi := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == backupCredentialsVolumeName })
			mi := slices.IndexFunc(writer.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == backupCredentialsVolumeName })
			require.GreaterOrEqual(t, vi, 0)
			require.GreaterOrEqual(t, mi, 0)
			volume := &pod.Spec.Volumes[vi]
			mount := &writer.VolumeMounts[mi]
			switch change {
			case "defaults":
				volume.Secret.Optional = ptr.To(false)
				pod.Spec.DNSPolicy = corev1.DNSClusterFirst
				writer.ImagePullPolicy = corev1.PullIfNotPresent
				writer.Env = append(writer.Env, corev1.EnvVar{Name: "EXTRA", Value: "value"})
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "extra",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
				writer.VolumeMounts = append(writer.VolumeMounts, corev1.VolumeMount{Name: "extra", MountPath: "/extra"})
			case "wrong mode":
				for i := range writer.Env {
					if writer.Env[i].Name == constants.EnvExecutorMode {
						writer.Env[i].Value = constants.ExecutorModeBackupAzureHTTPS
					}
				}
			case "duplicate mode":
				writer.Env = append(writer.Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: constants.ExecutorModeBackupAzureIdentity})
			case "duplicate identity":
				writer.Env = append(writer.Env, corev1.EnvVar{Name: constants.EnvBackupAzureIdentity, Value: "other"})
			case "wrong Secret":
				volume.Secret.SecretName = "another"
			case "duplicate volume":
				pod.Spec.Volumes = append(pod.Spec.Volumes, *volume)
			case "projected keys":
				volume.Secret.Items = []corev1.KeyToPath{{Key: "other", Path: "accountKey"}}
			case "duplicate mount":
				writer.VolumeMounts = append(writer.VolumeMounts, *mount)
			case "subpath":
				mount.SubPath = "unrelated-file"
			case "shadowed key":
				writer.VolumeMounts = append(writer.VolumeMounts, corev1.VolumeMount{Name: "extra", MountPath: mount.MountPath + "/accountKey"})
			}
			report, err := newBackupManager(newTestClient(t, pod)).snapshotReport(t.Context(), source)
			require.NoError(t, err)
			require.NotNil(t, report)
			require.NotEmpty(t, report.Digest)
			if change == "defaults" {
				require.Equal(t, constants.ExecutorModeRetentionAzureIdentity, report.RetentionMode)
			} else {
				require.Empty(t, report.RetentionMode)
			}
		})
	}
}

func TestRetentionLostSubmissionReadBackNeverCreates(t *testing.T) {
	m, c, cluster, _ := reserveRetentionFixture(t)
	original := m.adminOpsMutator
	m.WithAdminOpsStatusMutator(func(ctx context.Context, obj *api.OpenBaoCluster, mutate func(*api.OpenBaoCluster) error, ownership adminops.OwnershipPolicy) error {
		if err := original(ctx, obj, mutate, ownership); err != nil {
			return err
		}
		return errors.New("lost status read-back")
	})
	_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now().UTC())
	require.ErrorContains(t, err, "lost status read-back")
	jobs := &batchv1.JobList{}
	require.NoError(t, c.List(t.Context(), jobs))
	require.Len(t, jobs.Items, 1, "only the source Job exists")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
	m = newBackupManager(c)
	_, err = m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.NotNil(t, cluster.Status.Backup.Retention.Active)
	require.Equal(t, "ExecutionUnknown", cluster.Status.Backup.Retention.Conditions[0].Reason)
}

func TestRetentionLostCreateAcknowledgementBindsWithoutRetry(t *testing.T) {
	cluster, source := newRetentionSource(t)
	creates := 0
	c := fake.NewClientBuilder().WithScheme(testScheme).WithStatusSubresource(&api.OpenBaoCluster{}).
		WithObjects(cluster, source).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			creates++
			obj.SetUID("retention-worker-uid")
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			return errors.New("response lost")
		},
	}).Build()
	m := newBackupManager(c)
	require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now().UTC()))
	_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now().UTC())
	require.NoError(t, err)
	m = newBackupManager(c)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	_, err = m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, types.UID("retention-worker-uid"), cluster.Status.Backup.Retention.Active.UID)
	require.Equal(t, 1, creates)
}

func TestRetentionRequiresAllOwnedPodsToTerminate(t *testing.T) {
	for _, state := range []string{"running", "unlabelled running", "missing", "replaced UID", "terminated"} {
		t.Run(state, func(t *testing.T) {
			m, c, cluster, source := reserveRetentionFixture(t)
			t.Cleanup(NewMetrics(cluster.Namespace, cluster.Name).Clear)
			deleted := backupRetentionDeletedTotal.WithLabelValues(cluster.Namespace, cluster.Name)
			before := testutil.ToFloat64(deleted)
			run := cluster.Status.Backup.Retention.Active
			run.SubmittedAt = ptrToTime(time.Now().UTC())
			run.UID = "worker-uid"
			require.NoError(t, c.Status().Update(t.Context(), cluster))
			job := buildRetentionJob(source, run, retentionType)
			job.UID = run.UID
			if state == "replaced UID" {
				job.UID = "replacement-retention-worker"
			}
			managedBackupJobForCluster(job, cluster)
			job.Status.Succeeded = 1
			require.NoError(t, c.Create(t.Context(), job))
			report := RetentionReport{SourceJobUID: string(source.UID), Key: run.Key, Succeeded: true, Reason: "Completed", DeletedByCount: 2}
			if state != "missing" {
				pod := retentionWorkerPod(t, job, report, state == "running")
				require.NoError(t, c.Create(t.Context(), pod))
				if state == "unlabelled running" {
					pod = retentionWorkerPod(t, job, report, true)
					pod.Name += "-other"
					require.NoError(t, c.Create(t.Context(), pod))
				}
			}
			beforeKey := cluster.Status.Backup.LastBackupName
			// Finishing the frozen workload remains permitted after a spec change.
			cluster.Generation++
			cluster.Spec.Backup = nil
			require.NoError(t, c.Update(t.Context(), cluster))
			_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now().Add(time.Hour))
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.Equal(t, beforeKey, cluster.Status.Backup.LastBackupName)
			if state == "terminated" {
				require.Nil(t, cluster.Status.Backup.Retention.Active)
				require.Nil(t, cluster.Status.OperationLock)
				require.Equal(t, api.BackupRetentionSucceeded, cluster.Status.Backup.Retention.Last.Outcome)
				require.Equal(t, before+2, testutil.ToFloat64(deleted))
			} else {
				require.NotNil(t, cluster.Status.Backup.Retention.Active)
				require.NotNil(t, cluster.Status.OperationLock)
				require.Equal(t, before, testutil.ToFloat64(deleted))
			}
		})
	}
}

func TestRetentionLockReleasePinsSourceUIDAndMessage(t *testing.T) {
	const replacedSourceCluster = "source cluster replaced"
	for _, replacement := range []string{replacedSourceCluster, "new backup message"} {
		t.Run(replacement, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			stale := cluster.DeepCopy()
			if replacement == replacedSourceCluster {
				cluster.UID = "replacement-retention-source"
			} else {
				cluster.Status.OperationLock.Message = "backup job newer-backup"
			}
			c := newTestClient(t, cluster)
			err := newBackupManager(c).releaseRetentionLock(t.Context(), stale, source.Name)
			if replacement == replacedSourceCluster {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.NotNil(t, cluster.Status.OperationLock)
		})
	}
}

func TestRetentionWorkerTemplateContainsStorageOnly(t *testing.T) {
	for _, provider := range []string{"s3", "gcs", "azure"} {
		t.Run(provider, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Spec.Backup.Target.Provider = provider
			if provider != "s3" {
				cluster.Spec.Backup.Target.RoleARN = ""
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "storage-only", Namespace: cluster.Namespace},
				Data: map[string][]byte{"caCert": []byte("test-ca")}}
			cluster.Spec.Backup.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: secret.Name}
			cluster.Spec.Backup.Target.WorkloadIdentity = &api.WorkloadIdentityConfig{PodLabels: map[string]string{"azure.workload.identity/use": "true"}}
			mode := retentionType
			if provider == constants.StorageProviderAzure {
				cluster.Spec.Profile = api.ProfileHardened
				cluster.Spec.Backup.Target.Azure = &api.AzureTargetConfig{StorageAccount: "writer"}
				cluster.Spec.Backup.Target.Endpoint = "https://writer.blob.core.windows.net"
				mode = GuardedRetentionMode(provider, true)
			} else {
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "bao-token"}
			}
			job, err := newBackupManager(newTestClient(t, secret)).buildPreparedJob(t.Context(), cluster, JobOptions{
				JobName: source.Name, JobType: JobTypeScheduled, BackupKey: cluster.Status.Backup.LastBackupName,
				VerifiedExecutorDigest: "registry/executor@sha256:verified",
			})
			require.NoError(t, err)
			worker := buildRetentionJob(job, &api.BackupRetentionRun{Name: "retention", SourceJobUID: source.UID}, mode)
			require.Equal(t, backupServiceAccountName(cluster), worker.Spec.Template.Spec.ServiceAccountName)
			require.Equal(t, "registry/executor@sha256:verified", worker.Spec.Template.Spec.Containers[0].Image)
			require.Equal(t, "true", worker.Spec.Template.Labels["azure.workload.identity/use"])
			require.Equal(t, ComponentBackup, worker.Spec.Template.Labels[constants.LabelOpenBaoComponent])
			var requireHTTPS string
			for _, env := range worker.Spec.Template.Spec.Containers[0].Env {
				require.NotContains(t, []string{constants.EnvBackupAuthMethod, constants.EnvBackupJWTAuthRole, constants.EnvBackupTokenPath}, env.Name)
				if env.Name == constants.EnvBackupAzureRequireHTTPS {
					requireHTTPS = env.Value
				}
			}
			if provider == constants.StorageProviderAzure {
				require.Equal(t, "true", requireHTTPS)
				writerEnv := job.Spec.Template.Spec.Containers[0].Env
				index := slices.IndexFunc(writerEnv, func(v corev1.EnvVar) bool { return v.Name == constants.EnvBackupAzureIdentity })
				require.NotEqual(t, -1, index)
				require.True(t, strings.HasPrefix(writerEnv[index].Value, "workloadIdentity:"))
				workerEnv := worker.Spec.Template.Spec.Containers[0].Env
				require.Contains(t, workerEnv, writerEnv[index])
				require.Equal(t, []string{constants.ExecutorModeRetentionAzureIdentity}, executorModes(workerEnv))
			} else {
				require.Empty(t, requireHTTPS)
			}
			for _, volume := range worker.Spec.Template.Spec.Volumes {
				require.True(t, retentionStorageVolume(volume.Name), "%s", volume.Name)
				if volume.Projected != nil {
					for _, item := range volume.Projected.Sources {
						require.Equal(t, awsWebIdentityTokenAudience, item.ServiceAccountToken.Audience)
					}
				}
			}
			require.False(t, *worker.Spec.Template.Spec.AutomountServiceAccountToken)
			require.Zero(t, *worker.Spec.BackoffLimit)
		})
	}
}

func TestRetentionWorkerPreservesNestedS3Identity(t *testing.T) {
	for _, role := range []string{"nested-writer", ""} {
		t.Run("role="+role, func(t *testing.T) {
			cluster, _ := newRetentionSource(t)
			cluster.Spec.Backup.Target.Region = "legacy-region"
			cluster.Spec.Backup.Target.UsePathStyle = true
			cluster.Spec.Backup.Target.S3 = &api.S3TargetConfig{
				Region: ptr.To("nested-region"), UsePathStyle: ptr.To(false), RoleARN: ptr.To(role),
			}
			source, err := BuildJob(cluster, JobOptions{JobName: "source", JobType: JobTypeScheduled})
			require.NoError(t, err)
			worker := buildRetentionJob(source, &api.BackupRetentionRun{Name: "retention", SourceJobUID: "source-uid"}, retentionType)
			env := map[string]string{}
			for _, value := range worker.Spec.Template.Spec.Containers[0].Env {
				env[value.Name] = value.Value
			}
			require.Equal(t, "nested-region", env[constants.EnvBackupRegion])
			require.Equal(t, "false", env[constants.EnvBackupUsePathStyle])
			require.Equal(t, role, env[constants.EnvAWSRoleARN])
			var projected bool
			for _, volume := range worker.Spec.Template.Spec.Volumes {
				if volume.Name == awsWebIdentityVolumeName {
					projected = true
				}
			}
			require.Equal(t, role != "", projected)
			require.Equal(t, role != "", env[constants.EnvAWSWebIdentityTokenFile] != "")
		})
	}
}

func TestRetentionConflictingReceiptsDoNotHideRunningExecutor(t *testing.T) {
	m, c, cluster, source := reserveRetentionFixture(t)
	run := cluster.Status.Backup.Retention.Active
	job := buildRetentionJob(source, run, retentionType)
	job.UID = "worker-uid"
	report := RetentionReport{SourceJobUID: string(source.UID), Key: run.Key, Succeeded: true, Reason: "Completed"}
	for i := 0; i < 3; i++ {
		pod := retentionWorkerPod(t, job, report, i == 2)
		pod.Name = fmt.Sprintf("executor-%d", i)
		require.NoError(t, c.Create(t.Context(), pod))
		report.DeletedByCount++
	}
	stopped, receipt, err := m.observeRetentionPods(t.Context(), job, run)
	require.NoError(t, err)
	require.False(t, stopped)
	require.Nil(t, receipt)
}

func TestRecordedBackupSizeDuringRetention(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reserved   bool
		failRepair bool
	}{
		{name: "recorded before restart"},
		{name: "active retention", reserved: true},
		{name: "repair write fails with backup lock held", failRepair: true},
		{name: "repair write fails during retention", reserved: true, failRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Status.Backup.LastBackupSize = 8192
			cluster.Status.Backup.LatestSnapshot = &api.BackupSnapshotSummary{
				ClusterID: "source-id", Version: "2.7.4", Size: 4096,
				Digest: "sha256:" + strings.Repeat("a", 64),
			}
			c := newTestClient(t, cluster, source)
			m := newBackupManager(c)
			metrics := NewMetrics(cluster.Namespace, cluster.Name)
			t.Cleanup(metrics.Clear)
			metrics.SetLastSize(8192)
			ctx := t.Context()
			if tc.reserved {
				require.NoError(t, m.reserveRetention(ctx, cluster, source, time.Now().UTC()))
			}
			if tc.failRepair {
				write := m.adminOpsMutator
				m.WithAdminOpsStatusMutator(func(ctx context.Context, obj *api.OpenBaoCluster, mutate func(*api.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
					return write(ctx, obj, func(live *api.OpenBaoCluster) error {
						size := live.Status.Backup.LastBackupSize
						if err := mutate(live); err != nil {
							return err
						}
						if live.Status.Backup.LastBackupSize != size {
							return errors.New("size repair unavailable")
						}
						return nil
					}, policy)
				})
			}
			_, err := m.Reconcile(ctx, logr.Discard(), cluster)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			require.NotNil(t, cluster.Status.Backup.Retention)
			require.NotNil(t, cluster.Status.Backup.Retention.Active)
			require.NotNil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
			assertBackupGaugeValue(t, backupLastSizeBytes, cluster, 4096)
			if tc.failRepair {
				require.Equal(t, int64(8192), cluster.Status.Backup.LastBackupSize)
				_, err = newBackupManager(c).Reconcile(ctx, logr.Discard(), cluster)
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			}
			require.Equal(t, int64(4096), cluster.Status.Backup.LastBackupSize)
			require.Equal(t, source.Annotations["openbao.org/backup-key"], cluster.Status.Backup.LastBackupName)
		})
	}
}

func TestAlreadyRecordedSnapshotStillStartsRetentionAfterRestart(t *testing.T) {
	cluster, source := newRetentionSource(t)
	c := newTestClient(t, cluster, source)
	m := newBackupManager(c)
	observation := backupObservation{ownsLock: true, now: time.Now().UTC(),
		jobs: backupJobObservation{operationJob: source, mostRecentTerminal: source}}
	_, err := m.applyFinalizeBackup(t.Context(), logr.Discard(), cluster, nil, observation)
	require.NoError(t, err)
	require.NotNil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
	require.Equal(t, source.Annotations["openbao.org/backup-key"], cluster.Status.Backup.LastBackupName)
	jobs := &batchv1.JobList{}
	require.NoError(t, c.List(t.Context(), jobs, client.MatchingLabels{constants.LabelOpenBaoBackupType: retentionType}))
	require.Len(t, jobs.Items, 1)
}

func TestFinalizeBackupRefreshesSizeBeforeRetention(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int64
	}{
		{name: "validated size", size: 4096},
		{name: "unreported size"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Status.Backup.LastBackupName = "previous.snap"
			objects := []client.Object{cluster, source}
			if tt.size > 0 {
				report, err := json.Marshal(api.BackupSnapshotSummary{
					ClusterID: "source-id",
					Version:   "2.7.0",
					Size:      tt.size,
					Digest:    "sha256:" + strings.Repeat("a", 64),
				})
				require.NoError(t, err)
				objects = append(objects, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "backup-executor",
						Namespace:       source.Namespace,
						Labels:          backupExecutorPodLabels(source),
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(source, batchv1.SchemeGroupVersion.WithKind("Job"))},
					},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
						Name:  ComponentBackup,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(report)}},
					}}},
				})
			}
			manager := newBackupManager(newTestClient(t, objects...))
			previous := cluster.Status.Backup.DeepCopy()
			previous.LastBackupSize = 8192
			previous.LastBackupDuration = "10s"
			confirmed, patchErr := manager.patchBackupProgress(t.Context(), cluster, previous)
			require.NoError(t, patchErr)
			require.True(t, confirmed)
			metrics := NewMetrics(cluster.Namespace, cluster.Name)
			t.Cleanup(metrics.Clear)
			manager.syncBackupStatusMetrics(cluster, metrics)
			// A normal metrics sync can already have observed the new Job's duration.
			metrics.SetLastDuration(20)
			observation := backupObservation{ownsLock: true, now: time.Now().UTC(),
				jobs: backupJobObservation{operationJob: source, mostRecentTerminal: source}}

			_, err := manager.applyFinalizeBackup(t.Context(), logr.Discard(), cluster, metrics, observation)
			require.NoError(t, err)
			require.NotNil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
			assertBackupGaugeValue(t, backupLastDurationSeconds, cluster, 20)
			require.Equal(t, tt.size, cluster.Status.Backup.LastBackupSize)
			if tt.size == 0 {
				require.False(t, backupLastSizeBytes.DeleteLabelValues(cluster.Namespace, cluster.Name), "the previous size metric must be cleared")
			} else {
				assertBackupGaugeValue(t, backupLastSizeBytes, cluster, float64(tt.size))
			}
		})
	}
}

func TestRetentionWorkerDoesNotReuseSourceJobIdentityLabels(t *testing.T) {
	_, source := newRetentionSource(t)
	labels := map[string]string{
		batchv1.ControllerUidLabel: string(source.UID),
		batchv1.JobNameLabel:       source.Name,
		"controller-uid":           string(source.UID),
		"job-name":                 source.Name,
	}
	for name, value := range labels {
		source.Spec.Template.Labels[name] = value
	}
	source.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{batchv1.ControllerUidLabel: string(source.UID)}}
	worker := buildRetentionJob(source, &api.BackupRetentionRun{Name: "retention-worker", SourceJobUID: source.UID}, retentionType)
	for name, value := range labels {
		require.NotContains(t, worker.Spec.Template.Labels, name)
		require.NotContains(t, worker.Labels, name)
		require.Equal(t, value, source.Spec.Template.Labels[name], "source Job remains unchanged")
	}
	require.Nil(t, worker.Spec.Selector, "the API server assigns the new Job selector")
}
