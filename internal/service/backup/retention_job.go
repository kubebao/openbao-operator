package backup

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

var errAzureRetentionCredentialRead = errors.New("check Azure retention credentials")

type retentionSubmission struct {
	job             *batchv1.Job
	reason, message string
}

// A reservation can outlive the controller that created it. Only the successful
// source executor can report its supported mode, including for mirrored images
// and images pinned to a digest during verification.
func (m *Manager) retentionJobForSource(ctx context.Context, cluster *api.OpenBaoCluster,
	source *batchv1.Job, run *api.BackupRetentionRun) (retentionSubmission, error) {
	containers := source.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Name != ComponentBackup || containers[0].Image == "" {
		return retentionSubmission{reason: "UnsupportedExecutor",
			message: "Retention needs a supported backup executor template. Update the executor before the next backup."}, nil
	}
	provider, https := retentionStorageSettings(containers[0].Env)
	azureTarget := cluster.Spec.Backup != nil && cluster.Spec.Backup.Target.Provider == constants.StorageProviderAzure
	if cluster.Spec.Profile == api.ProfileHardened && (provider == constants.StorageProviderAzure || azureTarget) && !https {
		return retentionSubmission{reason: "SourceAzureHTTPSRequired",
			message: "Retention skipped because the source backup Job does not enforce HTTPS for Azure Blob Storage. The next compliant backup can run retention."}, nil
	}
	mode := retentionType
	switch provider {
	case constants.StorageProviderS3:
		// S3 uses the original retention protocol.
	case constants.StorageProviderGCS, constants.StorageProviderAzure:
		report, err := m.snapshotReport(ctx, source)
		if err != nil {
			return retentionSubmission{}, fmt.Errorf("observe source backup executor: %w", err)
		}
		mode = GuardedRetentionMode(provider, https)
		if report == nil || report.RetentionMode != mode {
			return retentionSubmission{reason: "RetentionModeUnsupported",
				message: "The source backup did not confirm support for guarded retention. Use an updated backup executor for the next backup."}, nil
		}
		if https {
			ready, err := m.azureRetentionReady(ctx, cluster, source)
			if err != nil {
				return retentionSubmission{}, err
			}
			if !ready {
				return retentionSubmission{reason: "SourceAzureIdentityChanged",
					message: "Retention skipped because the Azure storage method or destination could not be confirmed. Check the storage Secret before the next backup."}, nil
			}
		}
	default:
		return retentionSubmission{reason: "UnsupportedExecutor",
			message: "Retention needs a known storage provider in the source backup Job."}, nil
	}
	return retentionSubmission{job: buildRetentionJob(source, run, mode)}, nil
}

// The reservation already checks the source generation and UID. Secret data
// can change independently. Compare the live selection with the successful
// Job and copy only that Job's settings into the retention worker.
func (m *Manager) azureRetentionReady(ctx context.Context, cluster *api.OpenBaoCluster, source *batchv1.Job) (bool, error) {
	if cluster.Spec.Backup == nil || cluster.Spec.Backup.Target.Provider != constants.StorageProviderAzure ||
		cluster.Spec.Profile != api.ProfileHardened {
		return false, nil
	}
	target := cluster.Spec.Backup.Target
	ready, err := workloadidentity.EvaluateAzureStorage(ctx, m.reader, source.Namespace, target, false)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errAzureRetentionCredentialRead, err)
	}
	if ready.Status != metav1.ConditionTrue {
		return false, nil
	}
	pod := &source.Spec.Template.Spec
	expected := BuildEnvVars(cluster, JobOptions{AzureIdentity: ready.AzureIdentity})
	if !slices.Equal(retentionStorageEnv(expected), retentionStorageEnv(pod.Containers[0].Env)) ||
		pod.ServiceAccountName != backupServiceAccountName(cluster) {
		return false, nil
	}
	secret, ok := azureWriterSecret(pod, &pod.Containers[0])
	if target.CredentialsSecretRef == nil {
		return ok && secret == "", nil
	}
	return ok && secret == target.CredentialsSecretRef.Name, nil
}

// Match only the writer's storage inputs. Kubernetes defaults and unrelated
// injected volumes and environment variables can differ on the actual Pod.
func azureWriterSecret(spec *corev1.PodSpec, writer *corev1.Container) (string, bool) {
	var mode, name string
	for _, v := range writer.Env {
		switch v.Name {
		case constants.EnvExecutorMode:
			if mode != "" || v.ValueFrom != nil || v.Value != constants.ExecutorModeBackupAzureIdentity {
				return "", false
			}
			mode = v.Value
		case constants.EnvBackupCredentialsSecretName:
			if name != "" || v.ValueFrom != nil || v.Value == "" {
				return "", false
			}
			name = v.Value
		}
	}
	if mode == "" || !matchesAzureCredentialsMount(writer.VolumeMounts, name != "") {
		return "", false
	}
	found := false
	for _, volume := range spec.Volumes {
		if volume.Name != backupCredentialsVolumeName {
			continue
		}
		s := volume.Secret
		if found || s == nil || s.SecretName != name || len(s.Items) != 0 || ptr.Deref(s.Optional, false) {
			return "", false
		}
		found = true
	}
	return name, found == (name != "")
}

func matchesAzureCredentialsMount(mounts []corev1.VolumeMount, required bool) bool {
	found := false
	for _, m := range mounts {
		dst := path.Clean(m.MountPath)
		if m.Name != backupCredentialsVolumeName && dst != backupCredentialsMountPath &&
			!strings.HasPrefix(dst, backupCredentialsMountPath+"/") {
			continue
		}
		if found || m.Name != backupCredentialsVolumeName || m.MountPath != backupCredentialsMountPath ||
			!m.ReadOnly || m.SubPath != "" || m.SubPathExpr != "" {
			return false
		}
		found = true
	}
	return found == required
}

// buildRetentionJob keeps the successful backup's image and storage identity,
// without its OpenBao credentials, trust bundle, or Kubernetes API access.
func buildRetentionJob(source *batchv1.Job, run *api.BackupRetentionRun, mode string) *batchv1.Job {
	template := source.Spec.Template.DeepCopy()
	// The API server adds these labels to the source template. A new Job must
	// receive its own generated name and UID, including the legacy labels.
	for _, name := range []string{batchv1.ControllerUidLabel, batchv1.JobNameLabel, "controller-uid", "job-name"} {
		delete(template.Labels, name)
	}
	if template.Labels == nil {
		template.Labels = make(map[string]string)
	}
	template.Labels[constants.LabelOpenBaoBackupType] = retentionType
	template.Labels[labelRetentionRun] = string(run.SourceJobUID)
	template.Spec.AutomountServiceAccountToken = ptr.To(false)
	template.Spec.InitContainers = nil
	template.Spec.EphemeralContainers = nil
	executor := &template.Spec.Containers[0]
	executor.Name = retentionComponent
	executor.EnvFrom = nil
	executor.Env = retentionStorageEnv(executor.Env)
	executor.Env = append(executor.Env,
		corev1.EnvVar{Name: constants.EnvExecutorMode, Value: mode},
		corev1.EnvVar{Name: EnvRetentionPrefix, Value: run.Prefix},
		corev1.EnvVar{Name: EnvRetentionKey, Value: run.Key},
		corev1.EnvVar{Name: EnvRetentionRestoreTestKey, Value: run.RestoreTestKey},
		corev1.EnvVar{Name: EnvRetentionMaxCount, Value: strconv.FormatInt(int64(run.Policy.MaxCount), 10)},
		corev1.EnvVar{Name: EnvRetentionMaxAge, Value: run.Policy.MaxAge},
		corev1.EnvVar{Name: EnvRetentionDeadline, Value: run.DeadlineAt.UTC().Format(time.RFC3339)},
		corev1.EnvVar{Name: EnvRetentionSourceJobUID, Value: string(run.SourceJobUID)},
	)
	var mounts []corev1.VolumeMount
	for _, mount := range executor.VolumeMounts {
		if retentionStorageVolume(mount.Name) {
			mounts = append(mounts, mount)
		}
	}
	executor.VolumeMounts = mounts
	var volumes []corev1.Volume
	for _, volume := range template.Spec.Volumes {
		if retentionStorageVolume(volume.Name) {
			volumes = append(volumes, volume)
		}
	}
	template.Spec.Volumes = volumes
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: run.Name, Namespace: source.Namespace,
			Labels:      template.Labels,
			Annotations: map[string]string{annotationBackupGeneration: fmt.Sprint(run.Generation)}},
		Spec: batchv1.JobSpec{Template: *template, BackoffLimit: ptr.To(int32(0)),
			ActiveDeadlineSeconds: ptr.To(retentionJobDeadlineSeconds)},
	}
}

func retentionStorageEnv(source []corev1.EnvVar) []corev1.EnvVar {
	var env []corev1.EnvVar
	for _, value := range source {
		switch value.Name {
		case constants.EnvClusterNamespace, constants.EnvClusterName,
			constants.EnvBackupProvider, constants.EnvBackupEndpoint, constants.EnvBackupBucket,
			constants.EnvBackupPathPrefix, constants.EnvBackupRegion, constants.EnvBackupUsePathStyle,
			constants.EnvBackupInsecureSkipVerify, constants.EnvBackupGCSProject,
			constants.EnvBackupAzureStorageAccount, constants.EnvBackupAzureContainer,
			constants.EnvBackupAzureRequireHTTPS, constants.EnvBackupAzureIdentity,
			constants.EnvBackupCredentialsPath, constants.EnvAWSRoleARN, constants.EnvAWSWebIdentityTokenFile:
			env = append(env, value)
		}
	}
	return env
}

func retentionStorageSettings(env []corev1.EnvVar) (string, bool) {
	var provider, httpsPolicy, mode string
	for _, value := range env {
		switch value.Name {
		case constants.EnvBackupProvider:
			if value.ValueFrom != nil {
				return "", false
			}
			provider = strings.TrimSpace(value.Value)
		case constants.EnvBackupAzureRequireHTTPS:
			httpsPolicy = value.Value
		case constants.EnvExecutorMode:
			mode = value.Value
		}
	}
	provider = blobstore.EffectiveProvider(provider)
	return provider, provider == constants.StorageProviderAzure &&
		httpsPolicy == "true" && (mode == constants.ExecutorModeBackupAzureIdentity || mode == constants.ExecutorModeBackupAzureHTTPS)
}

func retentionStorageVolume(name string) bool {
	return name == backupCredentialsVolumeName || name == awsWebIdentityVolumeName
}
