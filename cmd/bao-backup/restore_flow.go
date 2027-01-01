package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portrestore "github.com/kubebao/openbao-operator/internal/port/restore"
	backupconfig "github.com/kubebao/openbao-operator/internal/service/backup"
)

type restoreSettings struct {
	key                  string
	bucket               string
	endpoint             string
	region               string
	usePathStyle         bool
	force                bool
	maxSnapshotSizeBytes int64
	beforeSubmit         func(context.Context, portopenbao.ClusterActions, string, int64) error
}

// runRestore executes the restore operation.
func runRestore(ctx context.Context) error {
	flag.Parse()

	fmt.Println("Starting restore operation...")

	cfg, err := backupconfig.LoadExecutorConfig()
	if err != nil {
		return categorizef(errConfigCategory, "failed to load configuration: %w", err)
	}
	fmt.Printf("Configuration loaded - cluster=%s, namespace=%s, replicas=%d\n",
		cfg.ClusterName, cfg.ClusterNamespace, cfg.ClusterReplicas)

	settings, err := resolveRestoreSettings(cfg)
	if err != nil {
		return categorize(errConfigCategory, err)
	}
	fmt.Printf("Restore key: %s\n", settings.key)

	deadline, err := restorePreparationDeadline()
	if err != nil {
		return categorize(errConfigCategory, err)
	}
	prepareCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	restoreCfg := buildRestoreExecutorConfig(cfg, settings)
	storageClient, err := openStorageClient(prepareCtx, &restoreCfg, existingBucket)
	if err != nil {
		return categorizef(errStorageCategory, "failed to create storage client: %w", err)
	}
	defer func() { _ = storageClient.Close() }()

	connection := &restoreConnection{config: cfg}
	settings.beforeSubmit = connection.claim
	return executeRestore(ctx, prepareCtx, storageClient, settings, constants.PathRestoreScratch,
		func(ctx context.Context) (portopenbao.ClusterActions, func(), error) {
			return connection.connect(ctx)
		})
}

// executeRestore completes staging and client preparation before sending any bytes
// to the destructive endpoint. The caller supplies the persisted preparation deadline.
func executeRestore(
	ctx, prepareCtx context.Context,
	storageClient blobstore.BlobStore,
	settings restoreSettings,
	scratchDir string,
	connect func(context.Context) (portopenbao.ClusterActions, func(), error),
) (err error) {
	budget, err := portrestore.ResolveSnapshotBudget(settings.maxSnapshotSizeBytes)
	if err != nil {
		return categorizef(errConfigCategory, "invalid restore snapshot budget: %w", err)
	}
	staged, err := downloadRestoreSnapshot(prepareCtx, storageClient, settings.key, scratchDir,
		budget.MaxBytes)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, staged.Close()) }()
	fmt.Printf("Snapshot staged: size=%d, digest=%s\n", staged.size, staged.digest)

	baoClient, closeClient, err := connect(prepareCtx)
	if err != nil {
		return err
	}
	defer closeClient()
	if err := prepareCtx.Err(); err != nil {
		return categorizef(errSnapshotCategory, "restore preparation expired: %w", err)
	}

	if settings.beforeSubmit == nil {
		return categorizef(errConfigCategory, "restore submission claim is required")
	}
	if err := settings.beforeSubmit(prepareCtx, baoClient, staged.digest, staged.size); err != nil {
		return err
	}
	if err := prepareCtx.Err(); err != nil {
		return fmt.Errorf("submission claim expired before POST: %w", err)
	}
	fmt.Println("Submitting staged snapshot to cluster...")
	// The HTTP transport owns its request body, but staging owns this descriptor.
	// Hide Close so transport cleanup cannot close the file before our cleanup.
	reader := struct{ io.Reader }{staged.file}
	if err := baoClient.Restore(ctx, reader, portopenbao.RestoreOptions{Force: settings.force}); err != nil {
		return categorizef(errSnapshotCategory, "failed to restore snapshot: %w", err)
	}
	_, _ = fmt.Fprintf(os.Stdout, "Snapshot restore request accepted from: %s\n", settings.key)
	return nil
}

func restorePreparationDeadline() (time.Time, error) {
	value := os.Getenv(constants.EnvRestorePreparationDeadline)
	deadline, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must contain an absolute RFC3339 deadline: %w",
			constants.EnvRestorePreparationDeadline, err)
	}
	if !time.Now().Before(deadline) {
		return time.Time{}, fmt.Errorf("restore preparation deadline has expired")
	}
	return deadline, nil
}

func findRestoreLeader(ctx context.Context, cfg *backupconfig.ExecutorConfig) (string, error) {
	fmt.Println("Finding cluster leader...")
	leaderCtx, leaderCancel := context.WithTimeout(ctx, 60*time.Second)
	defer leaderCancel()

	return findLeader(leaderCtx, cfg)
}

func buildRestoreExecutorConfig(
	cfg *backupconfig.ExecutorConfig,
	settings restoreSettings,
) backupconfig.ExecutorConfig {
	restoreCfg := *cfg
	restoreCfg.BackupBucket = settings.bucket
	restoreCfg.BackupEndpoint = settings.endpoint
	restoreCfg.BackupRegion = settings.region
	restoreCfg.BackupUsePathStyle = settings.usePathStyle

	if restoreCfg.BackupProvider == constants.StorageProviderGCS {
		endpointLower := strings.ToLower(settings.endpoint)
		if strings.Contains(endpointLower, "fake-gcs-server") || strings.HasPrefix(endpointLower, "http://") {
			restoreCfg.GCSUseEmulator = true
		}
	}

	return restoreCfg
}

func resolveRestoreSettings(cfg *backupconfig.ExecutorConfig) (restoreSettings, error) {
	if cfg == nil {
		return restoreSettings{}, fmt.Errorf("restore configuration is required")
	}

	settings := restoreSettings{
		key: strings.TrimSpace(os.Getenv(constants.EnvRestoreKey)),
	}
	if settings.key == "" {
		return restoreSettings{}, fmt.Errorf("%s environment variable is required", constants.EnvRestoreKey)
	}

	// The loader returns a complete key pair or nil. Only the controller knows
	// whether this restore can use the SDK credential chain without that pair.
	if cfg.BackupProvider == constants.StorageProviderS3 && cfg.StorageCredentials == nil &&
		os.Getenv(constants.EnvRestoreS3AllowSDKCredentials) != "true" {
		return restoreSettings{}, fmt.Errorf("S3 restore requires accessKeyId and secretAccessKey for this Job")
	}

	settings.bucket = strings.TrimSpace(os.Getenv(constants.EnvRestoreBucket))
	if settings.bucket == "" {
		settings.bucket = cfg.BackupBucket
	}

	settings.endpoint = strings.TrimSpace(os.Getenv(constants.EnvRestoreEndpoint))
	if settings.endpoint == "" {
		settings.endpoint = cfg.BackupEndpoint
	}
	if cfg.AzureRequireHTTPS && (settings.bucket != cfg.BackupBucket || settings.endpoint != cfg.BackupEndpoint) {
		return restoreSettings{}, fmt.Errorf("the Azure restore overrides must match the validated storage destination")
	}

	settings.region = strings.TrimSpace(os.Getenv(constants.EnvRestoreRegion))
	if settings.region == "" {
		settings.region = cfg.BackupRegion
	}

	settings.usePathStyle = strings.EqualFold(strings.TrimSpace(os.Getenv(constants.EnvRestoreUsePathStyle)), "true")
	forceValue := strings.TrimSpace(os.Getenv(constants.EnvRestoreForce))
	if forceValue != "" {
		force, err := strconv.ParseBool(forceValue)
		if err != nil {
			return restoreSettings{}, fmt.Errorf("invalid %s value %q: %w", constants.EnvRestoreForce, forceValue, err)
		}
		settings.force = force
	}

	if value := strings.TrimSpace(os.Getenv(constants.EnvRestoreMaxSnapshotSizeBytes)); value != "" {
		maxBytes, err := strconv.ParseInt(value, 10, 64)
		if err != nil || maxBytes <= 0 {
			return restoreSettings{}, fmt.Errorf("%s must be a positive integer in bytes",
				constants.EnvRestoreMaxSnapshotSizeBytes)
		}
		settings.maxSnapshotSizeBytes = maxBytes
	}
	budget, err := portrestore.ResolveSnapshotBudget(settings.maxSnapshotSizeBytes)
	if err != nil {
		return restoreSettings{}, fmt.Errorf("invalid restore snapshot budget: %w", err)
	}
	settings.maxSnapshotSizeBytes = budget.MaxBytes
	return settings, nil
}
