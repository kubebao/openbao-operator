package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestLoadStorageCredentials_PreservesRegionPresence(t *testing.T) {
	for _, fixture := range []string{"absent", "empty", "blank", "configured"} {
		t.Run(fixture, func(t *testing.T) {
			path := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(path, "accessKeyId"), []byte("file-access"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(path, "secretAccessKey"), []byte("file-secret"), 0o600))
			region := ""
			switch fixture {
			case "blank":
				region = " \n"
			case "configured":
				region = " eu-west-1\n"
			}
			if fixture != "absent" {
				require.NoError(t, os.WriteFile(filepath.Join(path, "region"), []byte(region), 0o600))
			}
			creds, err := loadStorageCredentials(path)
			require.NoError(t, err)
			want := ""
			if fixture == "configured" {
				want = "eu-west-1"
			}
			require.Equal(t, want, creds.Region)
			require.Equal(t, "file-access", creds.AccessKeyID)
			require.Equal(t, "file-secret", creds.SecretAccessKey)
		})
	}
}

func TestLoadS3StorageConfig_RegionOnlyRetainsAmbientAuthentication(t *testing.T) {
	path := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(path, "region"), []byte("eu-west-1"), 0o600))
	t.Setenv(constants.EnvBackupRegion, "us-east-1")
	t.Setenv(constants.EnvBackupUsePathStyle, "false")
	t.Setenv(constants.EnvBackupCredentialsPath, path)
	cfg := &ExecutorConfig{}
	require.NoError(t, loadS3StorageConfig(cfg))
	require.Equal(t, "eu-west-1", cfg.StorageRegion)
	require.Nil(t, cfg.StorageCredentials)
}
