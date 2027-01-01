package backup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestBackupJobName(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	if !strings.HasPrefix(jobName, "backup-test-cluster-") {
		t.Errorf("backupJobName() = %v, want prefix 'backup-test-cluster-'", jobName)
	}

	// Should contain timestamp
	if len(jobName) <= len("backup-test-cluster-") {
		t.Error("backupJobName() should include timestamp")
	}
}

func TestGetBackupExecutorImage(t *testing.T) {
	// Set OPERATOR_VERSION env var for tests (otherwise default is ":latest")
	t.Setenv(constants.EnvOperatorVersion, "1.0.0")

	tests := []struct {
		name        string
		cluster     *openbaov1alpha1.OpenBaoCluster
		want        string
		wantDefault bool // true if we expect the default image
	}{
		{
			name: "with image",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Backup: &openbaov1alpha1.BackupSchedule{
						Image:    "openbao-backup:0.1.0",
						Schedule: "0 3 * * *",
						Target: openbaov1alpha1.BackupTarget{
							Endpoint: "https://s3.amazonaws.com",
							Bucket:   "test-bucket",
						},
					},
				},
			},
			want:        "openbao-backup:0.1.0",
			wantDefault: false,
		},
		{
			name: "with empty image returns default",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Backup: &openbaov1alpha1.BackupSchedule{
						Image:    "",
						Schedule: "0 3 * * *",
						Target: openbaov1alpha1.BackupTarget{
							Endpoint: "https://s3.amazonaws.com",
							Bucket:   "test-bucket",
						},
					},
				},
			},
			want:        constants.DefaultBackupImageRepository + ":1.0.0",
			wantDefault: true,
		},
		{
			name: "with whitespace image returns default",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Backup: &openbaov1alpha1.BackupSchedule{
						Image:    "   ",
						Schedule: "0 3 * * *",
						Target: openbaov1alpha1.BackupTarget{
							Endpoint: "https://s3.amazonaws.com",
							Bucket:   "test-bucket",
						},
					},
				},
			},
			want:        constants.DefaultBackupImageRepository + ":1.0.0",
			wantDefault: true,
		},
		{
			name: "without backup config returns default",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			want:        constants.DefaultBackupImageRepository + ":1.0.0",
			wantDefault: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := portbackup.ExecutorImage(tt.cluster)
			if err != nil {
				t.Fatalf("GetBackupExecutorImage() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("GetBackupExecutorImage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetBackupExecutorImage_DefaultImageConfigurationError(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "")

	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Backup: &openbaov1alpha1.BackupSchedule{},
		},
	}

	_, err := portbackup.ExecutorImage(cluster)
	if err == nil {
		t.Fatal("GetBackupExecutorImage() error = nil, want error")
	}
	if reason, ok := operatorerrors.Reason(err); !ok || reason != constants.ReasonHelperImageConfigurationInvalid {
		t.Fatalf("reason = %q,%v want %q,true", reason, ok, constants.ReasonHelperImageConfigurationInvalid)
	}
}

func TestBuildBackupJob(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	jobName := testBackupJobName

	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test-key-12345",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	if job == nil {
		t.Fatal("buildBackupJob() returned nil")
	}

	if job.Name != jobName {
		t.Errorf("buildBackupJob() job.Name = %v, want %v", job.Name, jobName)
	}

	if job.Namespace != cluster.Namespace {
		t.Errorf("buildBackupJob() job.Namespace = %v, want %v", job.Namespace, cluster.Namespace)
	}

	// Verify labels
	expectedLabels := map[string]string{
		constants.LabelAppName:          constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: "backup",
	}
	for k, v := range expectedLabels {
		if job.Labels[k] != v {
			t.Errorf("buildBackupJob() label[%s] = %v, want %v", k, job.Labels[k], v)
		}
	}

	// Verify annotations
	if job.Annotations["openbao.org/backup-key"] != "test-key-12345" {
		t.Errorf("buildBackupJob() annotation[openbao.org/backup-key] = %v, want test-key-12345", job.Annotations["openbao.org/backup-key"])
	}

	// Verify Job spec
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Error("buildBackupJob() BackoffLimit should be 0")
	}

	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != backupJobTTLSeconds {
		t.Errorf("buildBackupJob() TTLSecondsAfterFinished = %v, want %v", job.Spec.TTLSecondsAfterFinished, backupJobTTLSeconds)
	}

	// Verify container
	if len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("buildBackupJob() containers count = %v, want 1", len(job.Spec.Template.Spec.Containers))
	}

	container := job.Spec.Template.Spec.Containers[0]
	if container.Name != "backup" {
		t.Errorf("buildBackupJob() container.Name = %v, want backup", container.Name)
	}

	if container.Image != cluster.Spec.Backup.Image {
		t.Errorf("buildBackupJob() container.Image = %v, want %v", container.Image, cluster.Spec.Backup.Image)
	}

	// Verify environment variables
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}

	expectedEnv := map[string]string{
		constants.EnvClusterNamespace:   cluster.Namespace,
		constants.EnvClusterName:        cluster.Name,
		constants.EnvClusterReplicas:    "3",
		constants.EnvBackupEndpoint:     cluster.Spec.Backup.Target.Endpoint,
		constants.EnvBackupBucket:       cluster.Spec.Backup.Target.Bucket,
		constants.EnvBackupPathPrefix:   cluster.Spec.Backup.Target.PathPrefix,
		constants.EnvBackupRegion:       "us-east-1",
		constants.EnvBackupUsePathStyle: "false",
		constants.EnvBackupKey:          "test-key-12345",
	}

	for k, v := range expectedEnv {
		if envMap[k] != v {
			t.Errorf("buildBackupJob() env[%s] = %v, want %v", k, envMap[k], v)
		}
	}

	// Verify security context
	securityContext := job.Spec.Template.Spec.SecurityContext
	if securityContext == nil {
		t.Fatal("buildBackupJob() SecurityContext should be set")
	}

	if securityContext.RunAsNonRoot == nil || !*securityContext.RunAsNonRoot {
		t.Error("buildBackupJob() RunAsNonRoot should be true")
	}

	if securityContext.RunAsUser == nil || *securityContext.RunAsUser != constants.UserBackup {
		t.Errorf("buildBackupJob() RunAsUser = %v, want %v", securityContext.RunAsUser, constants.UserBackup)
	}

	if securityContext.RunAsGroup == nil || *securityContext.RunAsGroup != constants.GroupBackup {
		t.Errorf("buildBackupJob() RunAsGroup = %v, want %v", securityContext.RunAsGroup, constants.GroupBackup)
	}
}

func TestBuildBackupJob_UsesVerifiedExecutorDigest(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	jobName := testBackupJobName
	verifiedDigest := "my-registry/backup:sha256:verified"

	job, err := BuildJob(cluster, JobOptions{
		JobName:                jobName,
		JobType:                JobTypeScheduled,
		BackupKey:              "test-key-12345",
		VerifiedExecutorDigest: verifiedDigest,
		Platform:               "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	if len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("buildBackupJob() containers count = %v, want 1", len(job.Spec.Template.Spec.Containers))
	}

	container := job.Spec.Template.Spec.Containers[0]
	if container.Image != verifiedDigest {
		t.Errorf("buildBackupJob() container.Image = %v, want %v", container.Image, verifiedDigest)
	}
}

func TestBuildBackupJob_WithCredentialsSecret(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.Target.CredentialsSecretRef = &corev1.LocalObjectReference{
		Name: backupCredentialsVolumeName,
	}

	jobName := testBackupJobName
	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test-key",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	container := job.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}

	if envMap[constants.EnvBackupCredentialsSecretName] != backupCredentialsVolumeName {
		t.Errorf(
			"buildBackupJob() BACKUP_CREDENTIALS_SECRET_NAME = %v, want %s",
			envMap[constants.EnvBackupCredentialsSecretName],
			backupCredentialsVolumeName,
		)
	}

	// Verify volume mount
	hasCredentialsMount := false
	for _, mount := range container.VolumeMounts {
		if mount.Name == backupCredentialsVolumeName {
			hasCredentialsMount = true
			if mount.MountPath != constants.PathBackupCredentials {
				t.Errorf("buildBackupJob() credentials mount path = %v, want %s", mount.MountPath, constants.PathBackupCredentials)
			}
		}
	}
	if !hasCredentialsMount {
		t.Error("buildBackupJob() should have backup-credentials volume mount")
	}

	// Verify volume
	hasCredentialsVolume := false
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == backupCredentialsVolumeName {
			hasCredentialsVolume = true
			if volume.Secret.SecretName != backupCredentialsVolumeName {
				t.Errorf(
					"buildBackupJob() credentials volume secret name = %v, want %s",
					volume.Secret.SecretName,
					backupCredentialsVolumeName,
				)
			}
			if volume.Secret.DefaultMode == nil || *volume.Secret.DefaultMode != 0400 {
				t.Errorf("buildBackupJob() credentials volume mode = %v, want 0400", volume.Secret.DefaultMode)
			}
		}
	}
	if !hasCredentialsVolume {
		t.Error("buildBackupJob() should have backup-credentials volume")
	}
}

func TestBuildBackupJob_WithJWTAuth(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole

	jobName := testBackupJobName
	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	container := job.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}

	if envMap[constants.EnvBackupJWTAuthRole] != testBackupJWTAuthRole {
		t.Errorf(
			"buildBackupJob() BACKUP_JWT_AUTH_ROLE = %v, want %s",
			envMap[constants.EnvBackupJWTAuthRole],
			testBackupJWTAuthRole,
		)
	}

	if envMap[constants.EnvBackupAuthMethod] != constants.BackupAuthMethodJWT {
		t.Errorf("buildBackupJob() BACKUP_AUTH_METHOD = %v, want %s", envMap[constants.EnvBackupAuthMethod], constants.BackupAuthMethodJWT)
	}

	// Verify projected volume is mounted for JWT token
	volumeMounts := make(map[string]bool)
	for _, mount := range container.VolumeMounts {
		volumeMounts[mount.Name] = true
	}
	if !volumeMounts["openbao-token"] {
		t.Error("buildBackupJob() expected openbao-token volume mount for JWT auth")
	}

	// Verify projected volume exists
	volumes := make(map[string]bool)
	for _, vol := range job.Spec.Template.Spec.Volumes {
		volumes[vol.Name] = true
		if vol.Name == "openbao-token" {
			if vol.Projected == nil {
				t.Error("buildBackupJob() expected openbao-token volume to be projected")
			} else if len(vol.Projected.Sources) == 0 {
				t.Error("buildBackupJob() expected openbao-token projected volume to have sources")
			} else {
				sat := vol.Projected.Sources[0].ServiceAccountToken
				if sat == nil {
					t.Error("buildBackupJob() expected openbao-token projected volume to have ServiceAccountToken source")
				} else {
					if sat.Path != "openbao-token" {
						t.Errorf("buildBackupJob() expected ServiceAccountToken path to be 'openbao-token', got %q", sat.Path)
					}
					if sat.Audience != "openbao-internal" {
						t.Errorf("buildBackupJob() expected ServiceAccountToken audience to be 'openbao-internal', got %q", sat.Audience)
					}
				}
			}
		}
	}
	if !volumes["openbao-token"] {
		t.Error("buildBackupJob() expected openbao-token projected volume for JWT auth")
	}
}

func TestBuildBackupJob_DoesNotMountTokenSecretWhenJWTAuthIsEffective(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{
		Name: "backup-token",
	}

	job, err := BuildJob(cluster, JobOptions{
		JobName:   testBackupJobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	container := job.Spec.Template.Spec.Containers[0]
	for _, mount := range container.VolumeMounts {
		if mount.Name == backupTokenVolumeName {
			t.Fatalf("buildBackupJob() mounted %q even though JWT auth is effective", backupTokenVolumeName)
		}
	}
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == backupTokenVolumeName {
			t.Fatalf("buildBackupJob() added %q volume even though JWT auth is effective", backupTokenVolumeName)
		}
	}
}

func TestBuildBackupJob_WithRoleARN(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.Target.RoleARN = "arn:aws:iam::123456789012:role/backup-role"

	jobName := testBackupJobName
	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	container := job.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}

	if envMap[constants.EnvAWSRoleARN] != cluster.Spec.Backup.Target.RoleARN {
		t.Errorf("buildBackupJob() AWS_ROLE_ARN = %v, want %v", envMap[constants.EnvAWSRoleARN], cluster.Spec.Backup.Target.RoleARN)
	}

	if envMap[constants.EnvAWSWebIdentityTokenFile] != awsWebIdentityTokenFile {
		t.Errorf("buildBackupJob() AWS_WEB_IDENTITY_TOKEN_FILE = %v, want %s", envMap[constants.EnvAWSWebIdentityTokenFile], awsWebIdentityTokenFile)
	}

	hasTokenMount := false
	for _, mount := range container.VolumeMounts {
		if mount.Name == awsWebIdentityVolumeName {
			hasTokenMount = true
			if mount.MountPath != "/var/run/secrets/aws" {
				t.Errorf("buildBackupJob() aws token mount path = %v, want /var/run/secrets/aws", mount.MountPath)
			}
		}
	}
	if !hasTokenMount {
		t.Error("buildBackupJob() expected aws-iam-token volume mount when RoleARN is set")
	}

	hasTokenVolume := false
	for _, vol := range job.Spec.Template.Spec.Volumes {
		if vol.Name != awsWebIdentityVolumeName {
			continue
		}
		hasTokenVolume = true
		if vol.Projected == nil || len(vol.Projected.Sources) != 1 {
			t.Fatal("buildBackupJob() expected aws-iam-token projected volume with one source")
		}

		sat := vol.Projected.Sources[0].ServiceAccountToken
		if sat == nil {
			t.Fatal("buildBackupJob() expected aws-iam-token projected volume to have ServiceAccountToken source")
		}
		if sat.Path != "token" {
			t.Errorf("buildBackupJob() expected aws token path to be 'token', got %q", sat.Path)
		}
		if sat.Audience != "sts.amazonaws.com" {
			t.Errorf("buildBackupJob() expected aws token audience to be 'sts.amazonaws.com', got %q", sat.Audience)
		}
	}
	if !hasTokenVolume {
		t.Error("buildBackupJob() expected aws-iam-token projected volume when RoleARN is set")
	}
}

func TestBuildBackupJob_WithWorkloadIdentityPodLabels(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.Target.Provider = constants.StorageProviderAzure
	cluster.Spec.Backup.Target.Bucket = "legacy-bucket"
	cluster.Spec.Backup.Target.Azure = &openbaov1alpha1.AzureTargetConfig{
		StorageAccount: "account", Container: "selected-container",
	}
	cluster.Spec.Backup.Target.WorkloadIdentity = &openbaov1alpha1.WorkloadIdentityConfig{
		PodLabels: map[string]string{
			"azure.workload.identity/use": "true",
			constants.LabelOpenBaoCluster: "should-not-override",
		},
	}

	job, err := BuildJob(cluster, JobOptions{
		JobName:   testBackupJobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  constants.PlatformKubernetes,
	})
	if err != nil {
		t.Fatalf("BuildJob() error = %v", err)
	}

	if got := job.Spec.Template.Labels["azure.workload.identity/use"]; got != "true" {
		t.Fatalf("pod label azure.workload.identity/use=%q, want true", got)
	}
	if got := job.Spec.Template.Labels[constants.LabelOpenBaoCluster]; got != cluster.Name {
		t.Fatalf("pod label %s=%q, want %q", constants.LabelOpenBaoCluster, got, cluster.Name)
	}
	if _, exists := job.Labels["azure.workload.identity/use"]; exists {
		t.Fatalf("job labels should not include workload identity pod labels")
	}
	assert.Equal(t, "test-cluster-backup-serviceaccount", job.Spec.Template.Spec.ServiceAccountName)
	assert.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name: constants.EnvBackupBucket, Value: "selected-container",
	})
	assert.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name: constants.EnvBackupAzureContainer, Value: "selected-container",
	})
}

func TestBuildBackupJob_WithTokenSecret(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{
		Name: "backup-token",
	}

	jobName := testBackupJobName
	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  "",
	})
	if err != nil {
		t.Fatalf("buildBackupJob() error = %v", err)
	}

	container := job.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}

	if envMap[constants.EnvBackupTokenSecretName] != "backup-token" {
		t.Errorf("buildBackupJob() BACKUP_TOKEN_SECRET_NAME = %v, want backup-token", envMap[constants.EnvBackupTokenSecretName])
	}

	if envMap[constants.EnvBackupAuthMethod] != constants.BackupAuthMethodToken {
		t.Errorf("buildBackupJob() BACKUP_AUTH_METHOD = %v, want %s", envMap[constants.EnvBackupAuthMethod], constants.BackupAuthMethodToken)
	}

	// Verify volume mount
	hasTokenMount := false
	for _, mount := range container.VolumeMounts {
		if mount.Name == "backup-token" {
			hasTokenMount = true
		}
	}
	if !hasTokenMount {
		t.Error("buildBackupJob() should have backup-token volume mount")
	}
}

func TestBuildBackupJob_UsesDefaultExecutorImage(t *testing.T) {
	// Set OPERATOR_VERSION env var for tests
	t.Setenv(constants.EnvOperatorVersion, "1.0.0")

	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.Image = "" // Empty - should use default

	jobName := testBackupJobName
	job, err := BuildJob(cluster, JobOptions{
		JobName:   jobName,
		JobType:   JobTypeScheduled,
		BackupKey: "test",
		Platform:  "",
	})

	if err != nil {
		t.Fatalf("buildBackupJob() unexpected error = %v", err)
	}

	if job == nil {
		t.Fatal("buildBackupJob() returned nil job")
	}

	container := job.Spec.Template.Spec.Containers[0]
	expectedImage := constants.DefaultBackupImageRepository + ":1.0.0"
	if container.Image != expectedImage {
		t.Errorf("buildBackupJob() container.Image = %v, want %v", container.Image, expectedImage)
	}
}

func TestEnsureBackupJob_CreatesJob(t *testing.T) {
	verifyTarget := func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, target string) {
		t.Helper()
		scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
		jobName := backupJobName(cluster, scheduled)
		reserveTestBackup(cluster, jobName)
		k8sClient := newTestClient(t, cluster)
		manager := newBackupJobManager(k8sClient)

		require.NoError(t, manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, jobName, testBackupAttempt(scheduled)))

		job := &batchv1.Job{}
		require.NoError(t, k8sClient.Get(t.Context(), types.NamespacedName{Namespace: cluster.Namespace, Name: jobName}, job))
		require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: target})
	}

	t.Run("original", func(t *testing.T) {
		verifyTarget(t, newTestClusterWithBackup("test-cluster", "default"), "test-cluster")
	})
	t.Run("promoted pool retained by rolling update", func(t *testing.T) {
		cluster := newTestClusterWithBackup("test-cluster", "default")
		cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
		cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
		verifyTarget(t, cluster, "test-cluster-promoted")
	})
	t.Run("verified handoff retains the previous installation record", func(t *testing.T) {
		cluster := newTestClusterWithBackup("test-cluster", "default")
		cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
		cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted",
		}
		cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
		verifyTarget(t, cluster, "test-cluster-promoted")
	})
	t.Run("later edits cannot retarget the serving pool", func(t *testing.T) {
		cluster := newTestClusterWithBackup("test-cluster", "default")
		cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
		cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
		cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas = "2.7.4", "openbao/openbao:2.7.4", 5
		verifyTarget(t, cluster, "test-cluster-retained")
	})
}

func TestEnsureBackupJob_RechecksServingPoolOnRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pool   *openbaov1alpha1.VoterPoolIdentity
		submit bool
	}{
		{name: "serving pool changed", pool: &openbaov1alpha1.VoterPoolIdentity{Revision: "other"}},
		{name: "serving identity lost with same retained name"},
		{name: "same pool recorded", pool: &openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"}, submit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted",
			}
			cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
			reserveTestBackup(cluster, testBackupJobName)
			patches := 0
			base := newTestClient(t, cluster)
			c := &backupCreateRecorder{Client: interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, resource string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					patches++
					if patches == 1 {
						// Change only status after the fresh read, forcing an optimistic retry.
						var live openbaov1alpha1.OpenBaoCluster
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &live))
						if tc.pool != nil {
							live.Status.BlueGreen = nil
						}
						live.Status.SetServingVoters(tc.pool)
						require.NoError(t, c.Status().Update(ctx, &live))
					}
					return c.SubResource(resource).Patch(ctx, obj, patch, opts...)
				},
			})}
			err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), cluster,
				testBackupJobName, testBackupAttempt(time.Now()))
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs))
			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, cluster.Generation, stored.Generation)
			require.Equal(t, tc.pool, stored.Status.ServingVoters())
			if tc.pool == nil {
				require.Equal(t, "source-promoted", portworkload.StableVoterStatefulSetName(&stored))
			}
			if tc.submit {
				require.NoError(t, err)
				require.Equal(t, 2, patches)
				require.Equal(t, []client.ObjectKey{{Namespace: "default", Name: testBackupJobName}}, c.submitted)
				require.Len(t, jobs.Items, 1)
				require.Contains(t, jobs.Items[0].Spec.Template.Spec.Containers[0].Env,
					corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: "source-promoted"})
				return
			}
			require.ErrorIs(t, err, errBackupObservationStale)
			require.Equal(t, 1, patches)
			require.Empty(t, c.submitted)
			require.Empty(t, jobs.Items)
			require.True(t, backupJobReserved(&stored, testBackupJobName))
		})
	}
}

func TestEnsureBackupJob_CreateAlreadyExists(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	name := backupJobName(cluster, scheduled)
	reserveTestBackup(cluster, name)
	base := newTestClient(t, cluster)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	var calls []string
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, got client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				require.Equal(t, key, got)
				calls = append(calls, "get")
			}
			return c.Get(ctx, got, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*batchv1.Job); ok {
				require.Equal(t, key, client.ObjectKeyFromObject(obj))
				calls = append(calls, "create")
				return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
			}
			return nil
		},
	})
	manager := newBackupJobManager(c)
	require.NoError(t, manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, name, testBackupAttempt(scheduled)))
	require.Equal(t, []string{"get", "create", "get"}, calls)
}

func TestEnsureBackupJob_CreateAlreadyExistsRejectsForeignJob(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	name := backupJobName(cluster, scheduled)
	reserveTestBackup(cluster, name)
	foreign := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}}
	base := newTestClient(t, cluster)
	c := &backupCreateRecorder{Client: interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// A foreign Job appears between the initial read and Create.
			require.NoError(t, c.Create(ctx, foreign))
			return c.Create(ctx, obj, opts...)
		},
	})}
	manager := newBackupJobManager(c)
	err := manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, name, testBackupAttempt(scheduled))
	assert.ErrorContains(t, err, "collided with an untrusted existing Job")
	assert.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")
	key := client.ObjectKeyFromObject(foreign)
	require.Equal(t, []client.ObjectKey{key}, c.submitted)
	var preserved batchv1.Job
	require.NoError(t, base.Get(t.Context(), key, &preserved))
	require.Equal(t, foreign.ResourceVersion, preserved.ResourceVersion)
	require.Empty(t, preserved.OwnerReferences)
}

func TestEnsureBackupJobKeepsExistingJob(t *testing.T) {
	for name, status := range map[string]batchv1.JobStatus{
		"running":   {Active: 1},
		"completed": {Succeeded: 1},
		"failed": {Failed: 1, Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "snapshot upload failed",
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("test-cluster", "default")
			scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
			job := newBackupJobForCluster(cluster, backupJobName(cluster, scheduled), scheduled)
			job.Status = status
			// A different receipt exposes an accidental overwrite.
			stampTestBackupReceipt(t, job, testBackupAttempt(scheduled.Add(time.Minute)))
			base := newTestClient(t, cluster, job)
			key := client.ObjectKeyFromObject(job)
			var before, after batchv1.Job
			require.NoError(t, base.Get(t.Context(), key, &before))

			c := &backupCreateRecorder{Client: base}
			recorder := events.NewFakeRecorder(10)
			manager := newBackupJobManager(c, recorder)
			require.NoError(t, manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, job.Name, testBackupAttempt(scheduled)))
			require.Empty(t, c.submitted)
			require.Empty(t, recorder.Events)
			require.NoError(t, base.Get(t.Context(), key, &after))
			require.Equal(t, before, after)
		})
	}
}

func TestProcessBackupJob_OlderResult(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		status    batchv1.JobStatus
		retain    bool
	}{
		{name: "recorded success can resume retention", key: " latest.snap ", status: batchv1.JobStatus{Succeeded: 1}, retain: true},
		{name: "older success", key: "older.snap", status: batchv1.JobStatus{Succeeded: 1}},
		{name: "older failure", status: batchv1.JobStatus{Failed: 1}},
		{
			name: "success takes precedence over a failed condition", key: "latest.snap", retain: true,
			status: batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
			}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Status.Backup.LastBackupTime = ptrToTime(now)
			cluster.Status.Backup.LastBackupName = "latest.snap"
			before := cluster.Status.Backup.DeepCopy()
			job := newBackupJobForCluster(cluster, testBackupJobName, now.Add(-time.Hour))
			job.Status = tc.status
			job.Annotations["openbao.org/backup-key"] = tc.key
			manager := newBackupManager(newTestClient(t, cluster))
			result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
			require.NoError(t, err)
			require.Equal(t, backupJobProcessResult{completed: true, successfulCompletion: tc.retain}, result)
			require.Equal(t, before, cluster.Status.Backup)
		})
	}
}

func TestProcessBackupJobResult_JobSucceeded(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	job := managedBackupJobForCluster(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: backupJobName(cluster, scheduled), Namespace: cluster.Namespace,
	}}, cluster)
	job.Annotations["openbao.org/backup-key"] = "test-key-abc"
	job.Status.Succeeded = 1
	manager := newBackupJobManager(newTestClient(t, cluster, job))

	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.True(t, result.statusUpdated)
	require.True(t, result.completed)
	require.True(t, result.successfulCompletion)
	status := cluster.Status.Backup
	require.NotNil(t, status.LastBackupTime)
	require.Equal(t, "test-key-abc", status.LastBackupName)
	require.Zero(t, status.ConsecutiveFailures)
	require.Empty(t, status.LastFailureReason)
	require.Empty(t, status.LastFailureMessage)
	require.Nil(t, status.LastFailureTime)
}

func TestProcessBackupJobResult_RecordsSizeFromExecutorReport(t *testing.T) {
	report := `{"clusterID":"source-id","version":"2.7.0","size":4096,"digest":"sha256:` + strings.Repeat("a", 64) + `"}`
	other := strings.Replace(report, strings.Repeat("a", 64), strings.Repeat("c", 64), 1)
	for _, tt := range []struct {
		name    string
		reports []string
		size    int64
	}{
		{name: "validated report", reports: []string{report}, size: 4096},
		{name: "matching reports", reports: []string{report, report}, size: 4096},
		{name: "conflicting reports", reports: []string{report, other}},
		{name: "legacy Job without report"},
		{name: "invalid report", reports: []string{"no snapshot report"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newRestoreTestSource("backup-report")
			cluster.Status.Backup = &openbaov1alpha1.BackupStatus{}
			job := newBackupJobForCluster(cluster, testBackupJobName, time.Now())
			job.Annotations["openbao.org/backup-key"] = "new.snap"
			job.Status.Succeeded = 1
			objects := make([]client.Object, 0, 2+len(tt.reports))
			objects = append(objects, cluster, job)
			for i, message := range tt.reports {
				objects = append(objects, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            fmt.Sprintf("executor-%d", i),
						Namespace:       job.Namespace,
						Labels:          backupExecutorPodLabels(job),
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
					},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
						Name: ComponentBackup,
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{Message: message},
						},
					}}},
				})
			}
			c := newTestClient(t, objects...)
			manager := newBackupManager(c)
			// Seed the previous result through the same status field manager.
			previous := cluster.Status.Backup.DeepCopy()
			previous.LastBackupName = "previous.snap"
			previous.LastBackupSize = 8192
			previous.LatestSnapshot = &openbaov1alpha1.BackupSnapshotSummary{
				ClusterID: "source-id",
				Version:   "2.7.0",
				Size:      8192,
				Digest:    "sha256:" + strings.Repeat("b", 64),
			}
			confirmed, patchErr := manager.patchBackupProgress(t.Context(), cluster, previous)
			require.NoError(t, patchErr)
			require.True(t, confirmed)

			result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
			require.NoError(t, err)
			require.True(t, result.successfulCompletion)

			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "new.snap", stored.Status.Backup.LastBackupName)
			require.Equal(t, tt.size, stored.Status.Backup.LastBackupSize)
			if tt.size == 0 {
				require.Nil(t, stored.Status.Backup.LatestSnapshot)
			}
			// A successful Job can lack evidence for unattended verification.
			require.NoError(t, newBackupManager(c).reconcileRestoreTest(t.Context(), logr.Discard(), &stored, time.Now()))
			children := &openbaov1alpha1.OpenBaoRestoreList{}
			require.NoError(t, c.List(t.Context(), children))
			if tt.size == 0 {
				require.Empty(t, children.Items)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
				require.NotNil(t, stored.Status.Backup.RestoreTest)
				require.Len(t, stored.Status.Backup.RestoreTest.Conditions, 1)
				require.Equal(t, "NoCompatibleSnapshot", stored.Status.Backup.RestoreTest.Conditions[0].Reason)
			} else {
				require.Len(t, children.Items, 1)
				require.Equal(t, "new.snap", children.Items[0].Spec.Source.Key)
				require.Equal(t, tt.size, children.Items[0].Spec.Source.ExpectedSize)
			}
		})
	}
}

func TestProcessBackupJobResult_RejectsForeignSucceededJob(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	jobName := backupJobName(cluster, time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC))
	foreignJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				"openbao.org/backup-key": "attacker-controlled-key",
			},
		},
		Status: batchv1.JobStatus{Succeeded: 1},
	}
	k8sClient := newTestClient(t, cluster, foreignJob)
	manager := newBackupJobManager(k8sClient)

	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, foreignJob, backupJobObservation{})
	assert.Equal(t, backupJobProcessResult{}, result)
	assert.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")
	assert.Nil(t, cluster.Status.Backup.LastBackupTime)
	assert.Empty(t, cluster.Status.Backup.LastBackupName)
}

func TestProcessBackupJobResult_RejectsSuccessfulJobWithoutBackupKey(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	jobName := backupJobName(cluster, time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC))
	succeededJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{Succeeded: 1},
	}, cluster)
	k8sClient := newTestClient(t, cluster, succeededJob)
	manager := newBackupJobManager(k8sClient)

	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, succeededJob, backupJobObservation{})
	assert.Equal(t, backupJobProcessResult{}, result)
	assert.ErrorContains(t, err, "without openbao.org/backup-key")
	assert.Nil(t, cluster.Status.Backup.LastBackupTime)
	assert.Empty(t, cluster.Status.Backup.LastBackupName)
}

func failedBackupJob(t *testing.T) (*Manager, *openbaov1alpha1.OpenBaoCluster, *batchv1.Job) {
	t.Helper()
	cluster := newTestClusterWithBackup("test-cluster", "default")
	job := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-test-cluster-20250115-030000", Namespace: cluster.Namespace, UID: "failed-job"},
		Status:     batchv1.JobStatus{Failed: 1},
	}, cluster)
	return newBackupJobManager(newTestClient(t, cluster, job)), cluster, job
}

func TestProcessBackupJobResult_JobFailed(t *testing.T) {
	manager, cluster, job := failedBackupJob(t)
	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.True(t, result.statusUpdated)
	require.True(t, result.completed)
	require.False(t, result.successfulCompletion)

	status := cluster.Status.Backup
	require.EqualValues(t, 1, status.ConsecutiveFailures)
	require.Equal(t, ReasonBackupFailed, status.LastFailureReason)
	require.NotNil(t, status.LastFailureTime)
	require.NotEmpty(t, status.LastFailureMessage)
	require.Contains(t, status.LastFailureMessage, "kubectl logs job/"+job.Name)
	require.Contains(t, status.LastFailureMessage, "generated ServiceAccount")
	require.EqualValues(t, "failed-job", status.LastFailedJobUID)
}

func TestProcessBackupJobResult_JobFailedIdempotent(t *testing.T) {
	manager, cluster, job := failedBackupJob(t)
	first, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.True(t, first.statusUpdated)
	require.EqualValues(t, 1, cluster.Status.Backup.ConsecutiveFailures)
	recorded := cluster.Status.Backup.DeepCopy()

	replay, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.False(t, replay.statusUpdated)
	require.EqualValues(t, 1, cluster.Status.Backup.ConsecutiveFailures)
	require.Equal(t, recorded, cluster.Status.Backup)

	// The same failure must also be idempotent after a restart.
	restarted := newBackupJobManager(manager.client)
	var stored openbaov1alpha1.OpenBaoCluster
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, restarted.reader.Get(t.Context(), key, &stored))
	require.Equal(t, recorded, stored.Status.Backup)
	var observed batchv1.Job
	require.NoError(t, restarted.reader.Get(t.Context(), client.ObjectKeyFromObject(job), &observed))
	replay, err = restarted.processBackupJob(t.Context(), logr.Discard(), &stored, &observed, backupJobObservation{})
	require.NoError(t, err)
	require.False(t, replay.statusUpdated)
	require.Equal(t, recorded, stored.Status.Backup)
	require.NoError(t, restarted.reader.Get(t.Context(), key, &stored))
	require.Equal(t, recorded, stored.Status.Backup)
}

func TestFailedBackupJobCountsOncePerUID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*openbaov1alpha1.OpenBaoCluster, *batchv1.Job)
		want   int32
	}{
		{name: "the failure condition arrives after the Pod counter", want: 1,
			change: func(_ *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) {
				job.Status.Conditions = []batchv1.JobCondition{{
					Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded",
				}}
			}},
		{name: "the backup configuration is withdrawn", want: 1,
			change: func(cluster *openbaov1alpha1.OpenBaoCluster, _ *batchv1.Job) { cluster.Spec.Backup = nil }},
		{name: "a later image check failed before submission", want: 1,
			change: func(cluster *openbaov1alpha1.OpenBaoCluster, _ *batchv1.Job) {
				setBackupFailure(cluster.Status.Backup, constants.ReasonBackupExecutorImageVerificationFailed, "no signature")
			}},
		{name: "an earlier release recorded the failure", want: 1,
			change: func(cluster *openbaov1alpha1.OpenBaoCluster, _ *batchv1.Job) {
				cluster.Status.Backup.LastFailedJobUID = ""
			}},
		{name: "a replacement reuses the name in the same second", want: 2,
			change: func(_ *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) { job.UID = "replacement-job" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, cluster, job := failedBackupJob(t)
			_, err := first.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
			require.NoError(t, err)
			require.EqualValues(t, 1, cluster.Status.Backup.ConsecutiveFailures)

			tc.change(cluster, job)
			before := cluster.Status.Backup.DeepCopy()
			restarted := newBackupJobManager(newTestClient(t, cluster, job))
			replay, err := restarted.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
			require.NoError(t, err)
			require.True(t, replay.completed)
			require.Equal(t, tc.want, cluster.Status.Backup.ConsecutiveFailures)
			require.Equal(t, tc.want > 1, replay.statusUpdated)
			if tc.want == 1 {
				require.Equal(t, before, cluster.Status.Backup)
				return
			}
			require.Equal(t, job.UID, cluster.Status.Backup.LastFailedJobUID)
		})
	}
}

func TestBackupJobFailureMessage_AppendsFailureHint(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backup-demo",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Failed: 1,
		},
	}

	message := backupJobFailureMessage(job, "Verify the generated ServiceAccount identity binding.")
	if !strings.Contains(message, "kubectl logs job/backup-demo -n default") {
		t.Fatalf("message = %q, want log guidance", message)
	}
	if !strings.Contains(message, "generated ServiceAccount identity binding") {
		t.Fatalf("message = %q, want appended failure hint", message)
	}
}

func TestBackupJobFailureMessage_UsesJobConditionMessage(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backup-test-cluster-20250115-030000",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{
					Type:    batchv1.JobFailed,
					Status:  corev1.ConditionTrue,
					Message: "snapshot upload failed",
				},
			},
		},
	}

	message := backupJobFailureMessage(job, "")
	assert.Contains(t, message, "snapshot upload failed")
	assert.Contains(t, message, "kubectl logs job/backup-test-cluster-20250115-030000 -n default")
}

func TestProcessBackupJobResult_JobNotFound(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	reserveTestBackup(cluster, "backup-test-cluster-20250115-030000")
	manager := newBackupJobManager(newTestClient(t, cluster))
	jobs, err := manager.observeBackupJobs(t.Context(), cluster)
	require.NoError(t, err)
	require.Nil(t, jobs.operationJob)
	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, jobs.operationJob, jobs)
	require.NoError(t, err)
	require.Zero(t, result)
}

func TestProcessBackupJobResult_JobRunning(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	job := managedBackupJobForCluster(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: backupJobName(cluster, scheduled), Namespace: cluster.Namespace,
	}}, cluster)
	job.Status.Active = 1
	manager := newBackupJobManager(newTestClient(t, cluster, job))
	result, err := manager.processBackupJob(t.Context(), logr.Discard(), cluster, job, backupJobObservation{})
	require.NoError(t, err)
	require.Zero(t, result)
}

func TestBuildBackupJob_SecurityContext(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	jobName := testBackupJobName

	tests := []struct {
		name     string
		platform string
		wantUser *int64
		wantGrp  *int64
		wantFS   *int64
	}{
		{
			name:     "kubernetes platform pins IDs",
			platform: constants.PlatformKubernetes,
			wantUser: ptr.To(constants.UserBackup),
			wantGrp:  ptr.To(constants.GroupBackup),
			wantFS:   ptr.To(constants.GroupBackup),
		},
		{
			name:     "openshift platform omits IDs",
			platform: constants.PlatformOpenShift,
			wantUser: nil,
			wantGrp:  nil,
			wantFS:   nil,
		},
		{
			name:     "empty platform defaults to pinning IDs",
			platform: "",
			wantUser: ptr.To(constants.UserBackup),
			wantGrp:  ptr.To(constants.GroupBackup),
			wantFS:   ptr.To(constants.GroupBackup),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job, err := BuildJob(cluster, JobOptions{
				JobName:   jobName,
				JobType:   JobTypeScheduled,
				BackupKey: "test-key",
				Platform:  tt.platform,
			})
			if err != nil {
				t.Fatalf("BuildJob() error = %v", err)
			}

			sc := job.Spec.Template.Spec.SecurityContext
			if sc == nil {
				t.Fatal("SecurityContext is nil")
			}

			if !ptrInt64Equal(sc.RunAsUser, tt.wantUser) {
				t.Errorf("RunAsUser = %v, want %v", ptrInt64Value(sc.RunAsUser), ptrInt64Value(tt.wantUser))
			}
			if !ptrInt64Equal(sc.RunAsGroup, tt.wantGrp) {
				t.Errorf("RunAsGroup = %v, want %v", ptrInt64Value(sc.RunAsGroup), ptrInt64Value(tt.wantGrp))
			}
			if !ptrInt64Equal(sc.FSGroup, tt.wantFS) {
				t.Errorf("FSGroup = %v, want %v", ptrInt64Value(sc.FSGroup), ptrInt64Value(tt.wantFS))
			}
		})
	}
}

func ptrInt64Equal(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ptrInt64Value(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}
