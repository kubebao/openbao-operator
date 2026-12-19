package backup

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
)

func TestGuardedRetentionMode(t *testing.T) {
	require.Equal(t, "retention-azure-https", GuardedRetentionMode(constants.StorageProviderAzure, true))
	require.Equal(t, "retention-guarded-storage", GuardedRetentionMode(constants.StorageProviderAzure, false))
	require.Equal(t, "retention-guarded-storage", GuardedRetentionMode(constants.StorageProviderGCS, false))
}

func TestAzureHTTPSExecutorRequiresMatchingStorageSettings(t *testing.T) {
	for _, mode := range []string{"backup-azure-https", "restore-azure-https", "retention-azure-https"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(constants.EnvExecutorMode, mode)
			t.Setenv(constants.EnvBackupBucket, "snapshots")
			t.Setenv(constants.EnvBackupCredentialsPath, t.TempDir())
			for _, tc := range []struct {
				provider, flag, skip string
				valid                bool
			}{
				{"azure", "true", "", true},
				{"azure", "true", "false", true},
				{"azure", "", "", false},
				{"azure", "false", "", false},
				{"azure", "true", "1", false},
				{"azure", "true", "invalid", false},
				{"s3", "true", "", false},
				{"gcs", "true", "", false},
			} {
				t.Setenv(constants.EnvBackupProvider, tc.provider)
				t.Setenv(constants.EnvBackupAzureRequireHTTPS, tc.flag)
				t.Setenv(constants.EnvBackupInsecureSkipVerify, tc.skip)
				cfg := &ExecutorConfig{}
				err := loadStorageConfig(cfg)
				if tc.valid {
					require.NoError(t, err)
					require.True(t, cfg.AzureRequireHTTPS)
				} else {
					require.ErrorContains(t, err, "Azure HTTPS", "%+v", tc)
				}
			}
		})
	}
}

func TestAzureHTTPSPreUpgradeJobs(t *testing.T) {
	const mirror = "registry.example.test/backup:0.7.1"
	t.Setenv(constants.EnvOperatorBackupImage, mirror)
	for _, tc := range []struct {
		name, override, digest, wantImage string
	}{
		{"default mirror", "", "", mirror},
		{"explicit older executor", "backup:0.7.0", "", "backup:0.7.0"},
		{"verified mirror", mirror, "registry.example.test/backup@sha256:verified", "registry.example.test/backup@sha256:verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Spec.Profile = api.ProfileHardened
			cluster.Spec.Backup.Image = tc.override
			cluster.Spec.Backup.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots"}
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			runtime := NewUpgradeStrategyRuntime(nil, nil)
			job, err := runtime.BuildPreUpgradeJob(cluster, portbackup.JobBuildOptions{
				JobName: "snapshot", FilenamePrefix: constants.BackupTypePreUpgrade,
				TargetStatefulSetName: "source-blue", VerifiedExecutorDigest: tc.digest,
			})
			require.NoError(t, err)
			container := job.Spec.Template.Spec.Containers[0]
			require.Equal(t, tc.wantImage, container.Image)
			require.Equal(t, []string{"backup-azure-https"}, executorModes(container.Env))
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvBackupAzureRequireHTTPS, Value: "true"})
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: "source-blue"})
		})
	}
}
