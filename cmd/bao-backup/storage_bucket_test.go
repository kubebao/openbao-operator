package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/adapter/storage"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
	backupconfig "github.com/kubebao/openbao-operator/internal/service/backup"
)

func TestS3RestoreRequiresDeclaredCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, mode, allowSDK string
		static, valid        bool
	}{
		{"JWT with CA only", constants.ExecutorModeRestore, "", false, false},
		{"JWT using SDK credentials", constants.ExecutorModeRestore, "true", false, true},
		{"JWT using explicit keys", constants.ExecutorModeRestore, "", true, true},
		{"static pair", constants.ExecutorModeRestoreReadOnlySource, "", true, true},
		{"CA only", constants.ExecutorModeRestoreReadOnlySource, "", false, false},
		{"CA with workload identity", constants.ExecutorModeRestoreReadOnlySource, "true", false, true},
		{"disabled", constants.ExecutorModeRestoreReadOnlySource, "false", false, false},
		{"invalid", constants.ExecutorModeRestoreReadOnlySource, "invalid", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configureStorageRegionTestEnv(t, "https://s3.example.test", dir, "us-east-1", "")
			t.Setenv(constants.EnvExecutorMode, tc.mode)
			t.Setenv(constants.EnvRestoreS3AllowSDKCredentials, tc.allowSDK)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "caCert"), []byte("test CA"), 0600))
			if tc.static {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "accessKeyId"), []byte("test"), 0600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "secretAccessKey"), []byte("test"), 0600))
			}
			cfg, err := backupconfig.LoadExecutorConfig()
			require.NoError(t, err)
			require.Equal(t, []byte("test CA"), cfg.StorageCACert)
			_, err = resolveRestoreSettings(cfg)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "S3 restore")
			}
		})
	}
}

func TestS3RestoreUsesExistingSource(t *testing.T) {
	const head, get = "HEAD /source/snapshot", "GET /source/snapshot"
	for _, tc := range []struct {
		name     string
		requests []s3Request
		wantErr  error
	}{
		{"missing bucket", []s3Request{{head, http.StatusNotFound}}, errVerificationCategory},
		{"metadata denied", []s3Request{{head, http.StatusForbidden}}, errVerificationCategory},
		{"download denied", []s3Request{{head, http.StatusOK}, {get, http.StatusForbidden}}, errStorageCategory},
		{"object read only", []s3Request{{head, http.StatusOK}, {get, http.StatusOK}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureS3BucketTest(t, tc.requests...)
			t.Setenv(constants.EnvRestoreBucket, "source")
			cfg, err := backupconfig.LoadExecutorConfig()
			require.NoError(t, err)
			settings, err := resolveRestoreSettings(cfg)
			require.NoError(t, err)
			source := buildRestoreExecutorConfig(cfg, settings)
			store := openTestS3Store(t, &source, existingBucket)

			staged, err := downloadRestoreSnapshot(t.Context(), store, settings.key, t.TempDir(),
				settings.maxSnapshotSizeBytes)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, staged)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, staged.Close()) })
			data, err := io.ReadAll(staged.file)
			require.NoError(t, err)
			require.Equal(t, "snapshot", string(data))
		})
	}
}

func TestS3BackupProvisionsMissingDestination(t *testing.T) {
	for _, tc := range []struct{ name, prefix string }{
		{"scheduled", ""}, {"pre-upgrade", constants.BackupTypePreUpgrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureS3BucketTest(t,
				s3Request{"HEAD /snapshots", http.StatusNotFound},
				s3Request{"PUT /snapshots", http.StatusOK},
			)
			t.Setenv(constants.EnvBackupFilenamePrefix, tc.prefix)
			cfg, err := backupconfig.LoadExecutorConfig()
			require.NoError(t, err)
			openTestS3Store(t, cfg, backupDestination)
		})
	}
}

func TestS3RetentionRequiresExistingBucket(t *testing.T) {
	configureS3BucketTest(t, s3Request{"GET /snapshots", http.StatusNotFound})
	const prefix = "backups/test/test/"
	t.Setenv(constants.EnvBackupPathPrefix, "backups")
	t.Setenv(backupconfig.EnvRetentionPrefix, prefix)
	t.Setenv(backupconfig.EnvRetentionKey, prefix+"2026-10-14T10-00-00Z-aaaaaaaa.snap")
	t.Setenv(backupconfig.EnvRetentionMaxCount, "1")
	t.Setenv(backupconfig.EnvRetentionMaxAge, "")
	t.Setenv(backupconfig.EnvRetentionSourceJobUID, "source-uid")
	t.Setenv(backupconfig.EnvRetentionDeadline, time.Now().Add(time.Minute).Format(time.RFC3339))
	cfg, err := backupconfig.LoadRetentionExecutorConfig()
	require.NoError(t, err)
	store := openTestS3Store(t, cfg.Storage, existingBucket)
	report, err := executeRetention(t.Context(), cfg, store)
	require.Error(t, err)
	require.Equal(t, backupconfig.RetentionReasonStorageListFailed, report.Reason)
}

type s3Request struct {
	methodPath string
	status     int
}

func configureS3BucketTest(t *testing.T, want ...s3Request) {
	t.Helper()
	var mu sync.Mutex
	handlerErrors := newHTTPHandlerErrors(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		request := r.Method + " " + strings.TrimSuffix(r.URL.Path, "/")
		if len(want) == 0 || request != want[0].methodPath {
			handlerErrors.Errorf("unexpected S3 request %s", request)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		status := want[0].status
		want = want[1:]
		if status == http.StatusOK && r.Method != http.MethodPut {
			http.ServeContent(w, r, "snapshot", time.Unix(1, 0), strings.NewReader("snapshot"))
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(func() {
		server.Close()
		require.Empty(t, want, "missing S3 requests")
	})
	configureStorageRegionTestEnv(t, server.URL, t.TempDir(), "us-east-1", "")
}

func openTestS3Store(t *testing.T, cfg *backupconfig.ExecutorConfig, purpose storagePurpose) blobstore.BlobStore {
	t.Helper()
	// The production opener must reject the loopback fixture before the SDK runs.
	_, err := openStorageClient(t.Context(), cfg, purpose)
	require.ErrorContains(t, err, "storage endpoint host")

	storageCfg, err := buildStorageConfig(cfg, purpose)
	require.NoError(t, err)
	require.True(t, storageCfg.ValidateEndpointRequests)
	storageCfg.ValidateEndpointRequests = false
	store, err := storage.OpenBlobStore(t.Context(), storageCfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}
