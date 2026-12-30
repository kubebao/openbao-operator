package backup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

var testScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)
	return scheme
}()

const (
	testBackupJobName         = "backup-test-cluster-20250101-120000"
	testBackupJWTAuthRole     = "backup-role"
	testPendingUpgradeVersion = "2.5.0"
)

func newTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	builder := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{})
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return builder.Build()
}

func newTestClusterWithBackup(name, namespace string) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			Backup: &openbaov1alpha1.BackupSchedule{
				Image:    "openbao-backup:0.1.0",
				Schedule: "0 3 * * *",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint:     "https://s3.amazonaws.com",
					Bucket:       "test-bucket",
					PathPrefix:   "backups",
					UsePathStyle: false,
				},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Backup: &openbaov1alpha1.BackupStatus{},
		},
	}
}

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
			got, err := GetBackupExecutorImage(tt.cluster)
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

	_, err := GetBackupExecutorImage(cluster)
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

func reserveTestBackup(cluster *openbaov1alpha1.OpenBaoCluster, name string) {
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup, Holder: backupOperationLockHolder, Message: backupJobLockMessage(name),
	}
}

func TestEnsureBackupJob_CreatesJob(t *testing.T) {
	verifyTarget := func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, target string) {
		t.Helper()
		scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
		jobName := backupJobName(cluster, scheduled)
		reserveTestBackup(cluster, jobName)
		k8sClient := newTestClient(t, cluster)
		manager := withTestAdminOpsStatusPersistence(
			NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
			k8sClient,
		)

		created, err := manager.ensureBackupJob(t.Context(), logr.Discard(), cluster, jobName, testBackupAttempt(scheduled))
		require.NoError(t, err)
		require.True(t, created)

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
			c := fake.NewClientBuilder().WithScheme(testScheme).WithStatusSubresource(cluster).WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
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
				}).Build()
			created, err := newBackupManager(c).ensureBackupJob(t.Context(), logr.Discard(), cluster,
				testBackupJobName, testBackupAttempt(time.Now()))
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs))
			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, cluster.Generation, stored.Generation)
			require.Equal(t, tc.pool, stored.Status.ServingVoters())
			if tc.pool == nil {
				require.Equal(t, "source-promoted", backupTargetStatefulSetName(&stored))
			}
			if tc.submit {
				require.NoError(t, err)
				require.True(t, created)
				require.Equal(t, 2, patches)
				require.Len(t, jobs.Items, 1)
				require.Contains(t, jobs.Items[0].Spec.Template.Spec.Containers[0].Env,
					corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: "source-promoted"})
				return
			}
			require.ErrorIs(t, err, errBackupObservationStale)
			require.False(t, created)
			require.Empty(t, jobs.Items)
			require.True(t, backupJobReserved(&stored, testBackupJobName))
		})
	}
}

func TestEnsureBackupJob_CreateAlreadyExists(t *testing.T) {
	ctx := context.Background()
	logger := logr.Discard()
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)
	reserveTestBackup(cluster, jobName)

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	created, err := manager.ensureBackupJob(ctx, logger, cluster, jobName, testBackupAttempt(scheduled))
	if err != nil {
		t.Fatalf("ensureBackupJob() error = %v", err)
	}
	if !created {
		t.Error("ensureBackupJob() should return true when create receives AlreadyExists")
	}
}

func TestEnsureBackupJob_CreateAlreadyExistsRejectsForeignJob(t *testing.T) {
	ctx := context.Background()
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)
	foreignJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      jobName,
		Namespace: cluster.Namespace,
	}}
	firstJobRead := true
	reserveTestBackup(cluster, jobName)

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, foreignJob).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*batchv1.Job); ok && firstJobRead {
					firstJobRead = false
					return apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
				}
				return nil
			},
		}).
		Build()
	manager := NewManager(
		k8sClient,
		testScheme,
		portopenbao.ClientConfig{},
		security.NewImageVerifier(logr.Discard(), k8sClient, nil),
		"",
	)

	created, err := manager.ensureBackupJob(ctx, logr.Discard(), cluster, jobName, testBackupAttempt(scheduled))
	assert.False(t, created)
	assert.ErrorContains(t, err, "collided with an untrusted existing Job")
	assert.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")

	preserved := &batchv1.Job{}
	assert.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(foreignJob), preserved))
}

func TestEnsureBackupJob_JobAlreadyRunning(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	runningJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Active: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, runningJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	created, err := manager.ensureBackupJob(ctx, logger, cluster, jobName, testBackupAttempt(scheduled))
	if err != nil {
		t.Fatalf("ensureBackupJob() error = %v", err)
	}

	if !created {
		t.Error("ensureBackupJob() should return true when job is running")
	}
}

func TestEnsureBackupJob_JobCompleted(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	completedJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, completedJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	created, err := manager.ensureBackupJob(ctx, logger, cluster, jobName, testBackupAttempt(scheduled))
	if err != nil {
		t.Fatalf("ensureBackupJob() error = %v", err)
	}

	if created {
		t.Error("ensureBackupJob() should return false when job is completed")
	}
}

func TestEnsureBackupJob_JobFailed(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	failedJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Failed: 1,
			Conditions: []batchv1.JobCondition{
				{
					Type:    batchv1.JobFailed,
					Status:  corev1.ConditionTrue,
					Message: "snapshot upload failed",
				},
			},
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, failedJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	created, err := manager.ensureBackupJob(ctx, logger, cluster, jobName, testBackupAttempt(scheduled))
	if err != nil {
		t.Fatalf("ensureBackupJob() error = %v", err)
	}

	if created {
		t.Error("ensureBackupJob() should return false when job failed")
	}
}

// Production passes its observed Job directly. These tests read the fixture
// by name and leave the ownership check to processBackupJob.
func (m *Manager) processBackupJobResult(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, jobName string,
) (backupJobProcessResult, error) {
	job := &batchv1.Job{}
	key := types.NamespacedName{Namespace: cluster.Namespace, Name: jobName}
	if err := m.reader.Get(ctx, key, job); apierrors.IsNotFound(err) {
		job = nil
	} else if err != nil {
		return backupJobProcessResult{}, fmt.Errorf("failed to get backup Job %s: %w", key, err)
	}
	return m.processBackupJob(ctx, logger, cluster, job)
}

func TestProcessBackupJob_OlderResult(t *testing.T) {
	for _, tc := range []struct {
		name, key         string
		succeeded, failed int32
		retain            bool
	}{
		{name: "recorded success can resume retention", key: " latest.snap ", succeeded: 1, retain: true},
		{name: "older success", key: "older.snap", succeeded: 1},
		{name: "older failure", failed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Status.Backup.LastBackupTime = ptrToTime(now)
			cluster.Status.Backup.LastBackupName = "latest.snap"
			before := cluster.Status.Backup.DeepCopy()
			job := newBackupJobForCluster(cluster, testBackupJobName, now.Add(-time.Hour))
			job.Status.Succeeded, job.Status.Failed = tc.succeeded, tc.failed
			job.Annotations["openbao.org/backup-key"] = tc.key
			result, err := newBackupManager(newTestClient(t, cluster)).processBackupJob(t.Context(), logr.Discard(), cluster, job)
			require.NoError(t, err)
			require.Equal(t, backupJobProcessResult{completed: true, successfulCompletion: tc.retain}, result)
			require.Equal(t, before, cluster.Status.Backup)
		})
	}
}

func TestProcessBackupJobResult_JobSucceeded(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	succeededJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				"openbao.org/backup-key": "test-key-abc",
			},
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, cluster, succeededJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	result, err := manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() error = %v", err)
	}

	// Verify status was updated
	if !result.statusUpdated {
		t.Error("processBackupJobResult() should return true when job succeeded")
	}
	if !result.completed || !result.successfulCompletion {
		t.Fatalf("processBackupJobResult() result = %#v, want successful completion", result)
	}

	if cluster.Status.Backup.LastBackupTime == nil {
		t.Error("processBackupJobResult() should set LastBackupTime")
	}

	if cluster.Status.Backup.LastBackupName != "test-key-abc" {
		t.Errorf("processBackupJobResult() LastBackupName = %v, want test-key-abc", cluster.Status.Backup.LastBackupName)
	}

	if cluster.Status.Backup.ConsecutiveFailures != 0 {
		t.Errorf("processBackupJobResult() ConsecutiveFailures = %v, want 0", cluster.Status.Backup.ConsecutiveFailures)
	}

	if cluster.Status.Backup.LastFailureReason != "" {
		t.Errorf("processBackupJobResult() LastFailureReason = %v, want empty", cluster.Status.Backup.LastFailureReason)
	}
	if cluster.Status.Backup.LastFailureMessage != "" {
		t.Errorf("processBackupJobResult() LastFailureMessage = %v, want empty", cluster.Status.Backup.LastFailureMessage)
	}
	if cluster.Status.Backup.LastFailureTime != nil {
		t.Errorf("processBackupJobResult() LastFailureTime = %#v, want nil", cluster.Status.Backup.LastFailureTime)
	}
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

			result, err := manager.processBackupJobResult(t.Context(), logr.Discard(), cluster, job.Name)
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
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	result, err := manager.processBackupJobResult(context.Background(), logr.Discard(), cluster, jobName)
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
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	result, err := manager.processBackupJobResult(context.Background(), logr.Discard(), cluster, jobName)
	assert.Equal(t, backupJobProcessResult{}, result)
	assert.ErrorContains(t, err, "without openbao.org/backup-key")
	assert.Nil(t, cluster.Status.Backup.LastBackupTime)
	assert.Empty(t, cluster.Status.Backup.LastBackupName)
}

func TestProcessBackupJobResult_JobFailed(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Status.Backup.ConsecutiveFailures = 0
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	failedJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Failed: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, cluster, failedJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	result, err := manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() error = %v", err)
	}

	// Verify status was updated
	if !result.statusUpdated {
		t.Error("processBackupJobResult() should return true when job failed")
	}
	if !result.completed || result.successfulCompletion {
		t.Fatalf("processBackupJobResult() result = %#v, want failed completion", result)
	}

	if cluster.Status.Backup.ConsecutiveFailures != 1 {
		t.Errorf("processBackupJobResult() ConsecutiveFailures = %v, want 1", cluster.Status.Backup.ConsecutiveFailures)
	}

	if cluster.Status.Backup.LastFailureReason != ReasonBackupFailed {
		t.Fatalf("LastFailureReason = %q, want %q", cluster.Status.Backup.LastFailureReason, ReasonBackupFailed)
	}
	if cluster.Status.Backup.LastFailureMessage == "" {
		t.Fatal("processBackupJobResult() should set LastFailureMessage")
	}
	if cluster.Status.Backup.LastFailureTime == nil {
		t.Fatal("processBackupJobResult() should set LastFailureTime")
	}
	if !strings.Contains(cluster.Status.Backup.LastFailureMessage, "kubectl logs job/") {
		t.Fatalf("LastFailureMessage = %q, want log guidance", cluster.Status.Backup.LastFailureMessage)
	}
	if !strings.Contains(cluster.Status.Backup.LastFailureMessage, "generated ServiceAccount") {
		t.Fatalf("LastFailureMessage = %q, want identity guidance", cluster.Status.Backup.LastFailureMessage)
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

func TestProcessBackupJobResult_JobFailedIdempotent(t *testing.T) {
	// This test verifies that processBackupJobResult is idempotent for failed jobs.
	// Calling it multiple times for the same failed job should only increment
	// ConsecutiveFailures once, not on every call.
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Status.Backup.ConsecutiveFailures = 0
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	failedJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Failed: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, cluster, failedJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	// First call should update status
	result, err := manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() first call error = %v", err)
	}
	if !result.statusUpdated {
		t.Error("processBackupJobResult() first call should return true")
	}
	if cluster.Status.Backup.ConsecutiveFailures != 1 {
		t.Errorf("processBackupJobResult() first call ConsecutiveFailures = %v, want 1", cluster.Status.Backup.ConsecutiveFailures)
	}

	// Second call should NOT update status (already processed)
	result, err = manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() second call error = %v", err)
	}
	if result.statusUpdated {
		t.Error("processBackupJobResult() second call should return false (already processed)")
	}
	// ConsecutiveFailures should still be 1, not 2
	if cluster.Status.Backup.ConsecutiveFailures != 1 {
		t.Errorf("processBackupJobResult() second call ConsecutiveFailures = %v, want 1 (idempotent)", cluster.Status.Backup.ConsecutiveFailures)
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
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)

	// Should not error when job doesn't exist
	result, err := manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() with missing job should not error, got: %v", err)
	}

	if result.statusUpdated {
		t.Error("processBackupJobResult() should return false when job doesn't exist")
	}
}

func TestProcessBackupJobResult_JobRunning(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	scheduled := time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC)
	jobName := backupJobName(cluster, scheduled)

	runningJob := managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
		},
		Status: batchv1.JobStatus{
			Active: 1,
		},
	}, cluster)

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t, runningJob)
	manager := withTestAdminOpsStatusPersistence(
		NewManager(k8sClient, testScheme, portopenbao.ClientConfig{}, security.NewImageVerifier(logr.Discard(), k8sClient, nil), ""),
		k8sClient,
	)
	manager.operatorImageVerifier = security.NewImageVerifier(log.Log.WithName("backup-image-verifier"), k8sClient, nil)

	result, err := manager.processBackupJobResult(ctx, logger, cluster, jobName)
	if err != nil {
		t.Fatalf("processBackupJobResult() error = %v", err)
	}

	// Status should indicate backup is in progress
	// (We can't easily test the condition without exposing setBackingUpCondition)
	// Status was updated (condition set) but job is still running, so no requeue needed
	if result.statusUpdated {
		t.Error("processBackupJobResult() should return false when job is still running")
	}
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
