package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kubebao/openbao-operator/internal/adapter/storageenv"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

// loadStorageConfig loads backup storage endpoint, bucket, and path configuration.
func loadStorageConfig(cfg *ExecutorConfig) error {
	cfg.BackupProvider = blobstore.EffectiveProvider(strings.TrimSpace(os.Getenv(constants.EnvBackupProvider)))
	switch os.Getenv(constants.EnvExecutorMode) {
	case constants.ExecutorModeBackupAzureHTTPS, constants.ExecutorModeRestoreAzureHTTPS, constants.ExecutorModeRetentionAzureHTTPS:
		return fmt.Errorf("legacy Azure HTTPS Jobs lack a storage identity selection")
	case constants.ExecutorModeBackupAzureIdentity, constants.ExecutorModeRestoreAzureIdentity, constants.ExecutorModeRetentionAzureIdentity:
		if cfg.BackupProvider != constants.StorageProviderAzure || os.Getenv(constants.EnvBackupAzureRequireHTTPS) != "true" {
			return fmt.Errorf("the Azure HTTPS executor requires Azure storage and %s=true", constants.EnvBackupAzureRequireHTTPS)
		}
		if value := strings.TrimSpace(os.Getenv(constants.EnvBackupInsecureSkipVerify)); value != "" {
			if skip, err := strconv.ParseBool(value); err != nil || skip {
				return fmt.Errorf("the Azure HTTPS executor requires certificate verification")
			}
		}
		if os.Getenv(constants.EnvBackupAzureIdentity) == "" {
			return fmt.Errorf("the Azure HTTPS executor requires a storage identity selection")
		}
	default:
		if os.Getenv(constants.EnvBackupAzureIdentity) != "" {
			return fmt.Errorf("the Azure storage identity requires a matching executor mode")
		}
	}

	cfg.BackupEndpoint = strings.TrimSpace(os.Getenv(constants.EnvBackupEndpoint))
	cfg.BackupBucket = strings.TrimSpace(os.Getenv(constants.EnvBackupBucket))
	if cfg.BackupBucket == "" {
		return fmt.Errorf("%s environment variable is required", constants.EnvBackupBucket)
	}

	cfg.BackupPathPrefix = strings.TrimSpace(os.Getenv(constants.EnvBackupPathPrefix))
	cfg.BackupFilenamePrefix = strings.TrimSpace(os.Getenv(constants.EnvBackupFilenamePrefix))
	cfg.BackupKey = strings.TrimSpace(os.Getenv(constants.EnvBackupKey))
	caCert, err := loadStorageCACert(backupCredentialsPath())
	if err != nil {
		return fmt.Errorf("failed to load storage CA certificate: %w", err)
	}
	cfg.StorageCACert = caCert

	switch cfg.BackupProvider {
	case constants.StorageProviderS3:
		return loadS3StorageConfig(cfg)
	case constants.StorageProviderGCS:
		return loadGCSStorageConfig(cfg)
	case constants.StorageProviderAzure:
		return loadAzureStorageConfig(cfg)
	default:
		return nil
	}
}

func loadStorageCACert(credsPath string) ([]byte, error) {
	cleanCredsPath, err := validatePath("/", credsPath)
	if err != nil {
		return nil, fmt.Errorf("invalid credentials path: %w", err)
	}
	caCertPath, err := validatePath(cleanCredsPath, filepath.Join(cleanCredsPath, blobstore.SecretKeyCACert))
	if err != nil {
		return nil, fmt.Errorf("invalid CA certificate path: %w", err)
	}
	data, err := os.ReadFile(caCertPath) // #nosec G304 -- Path validated under the credentials directory.
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read storage CA certificate: %w", err)
	}
	return data, nil
}

func loadS3StorageConfig(cfg *ExecutorConfig) error {
	cfg.BackupRegion = blobstore.ResolveDestination(blobstore.Destination{
		Provider: cfg.BackupProvider,
		Region:   strings.TrimSpace(os.Getenv(constants.EnvBackupRegion)),
	}, "").Region

	usePathStyleStr := strings.TrimSpace(os.Getenv(constants.EnvBackupUsePathStyle))
	if usePathStyleStr != "" {
		usePathStyle, err := strconv.ParseBool(usePathStyleStr)
		if err != nil {
			return fmt.Errorf("invalid BACKUP_USE_PATH_STYLE value %q: %w", usePathStyleStr, err)
		}
		cfg.BackupUsePathStyle = usePathStyle
	}

	creds, err := loadStorageCredentials(backupCredentialsPath())
	if err != nil {
		return fmt.Errorf("failed to load storage credentials: %w", err)
	}
	cfg.StorageCredentials = creds
	region, err := loadStorageRegion(backupCredentialsPath())
	if err != nil {
		return fmt.Errorf("failed to load storage region: %w", err)
	}
	cfg.StorageRegion = region
	return nil
}

func loadStorageRegion(credsPath string) (string, error) {
	cleanCredsPath, err := validatePath("/", credsPath)
	if err != nil {
		return "", fmt.Errorf("invalid credentials path: %w", err)
	}
	regionPath, err := validatePath(cleanCredsPath, filepath.Join(cleanCredsPath, blobstore.SecretKeyRegion))
	if err != nil {
		return "", fmt.Errorf("invalid region path: %w", err)
	}
	data, err := os.ReadFile(regionPath) // #nosec G304 -- Path validated under the credentials directory.
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read storage region: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func loadGCSStorageConfig(cfg *ExecutorConfig) error {
	cfg.GCSProject = strings.TrimSpace(os.Getenv(constants.EnvBackupGCSProject))

	gcsCredsPath := filepath.Clean(filepath.Join(backupCredentialsPath(), "credentials.json"))
	if data, err := os.ReadFile(gcsCredsPath); err == nil { // #nosec G304
		cfg.GCSCredentialsJSON = data
	}

	endpoint := strings.TrimSpace(os.Getenv(constants.EnvBackupEndpoint))
	if endpoint == "" {
		endpoint = cfg.BackupEndpoint
	}
	if strings.Contains(strings.ToLower(endpoint), "fake-gcs-server") || strings.HasPrefix(strings.ToLower(endpoint), "http://") {
		cfg.GCSUseEmulator = true
	}

	return nil
}

func loadAzureStorageConfig(cfg *ExecutorConfig) error {
	cfg.AzureStorageAccount = strings.TrimSpace(os.Getenv(constants.EnvBackupAzureStorageAccount))
	cfg.AzureContainer = strings.TrimSpace(os.Getenv(constants.EnvBackupAzureContainer))
	if value := strings.TrimSpace(os.Getenv(constants.EnvBackupAzureRequireHTTPS)); value != "" {
		required, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("%s must be a boolean", constants.EnvBackupAzureRequireHTTPS)
		}
		cfg.AzureRequireHTTPS = required
	}

	credsPath := backupCredentialsPath()

	var err error
	cfg.AzureConnectionString, err = readAzureCredential(credsPath, "connectionString")
	if err != nil && cfg.AzureRequireHTTPS {
		return err
	}
	if cfg.AzureConnectionString == "" || !cfg.AzureRequireHTTPS {
		cfg.AzureAccountKey, err = readAzureCredential(credsPath, "accountKey")
		if err != nil && cfg.AzureRequireHTTPS {
			return err
		}
	}
	if !cfg.AzureRequireHTTPS {
		return nil
	}
	container := cfg.AzureContainer
	if container == "" {
		container = cfg.BackupBucket
	}
	// Compute the method from the mounted files exactly once. The SDK will
	// use these same values, even if the Secret rotates again.
	actual, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
		StorageAccount: cfg.AzureStorageAccount, Container: container, Endpoint: cfg.BackupEndpoint,
		AccountKey: cfg.AzureAccountKey, ConnectionString: cfg.AzureConnectionString, AllowWorkloadIdentity: true,
	})
	if err != nil {
		return fmt.Errorf("validate mounted Azure credentials: %w", err)
	}
	if actual != os.Getenv(constants.EnvBackupAzureIdentity) {
		return fmt.Errorf("the Azure storage identity or destination changed. Check the storage Secret and start a new operation")
	}
	return nil
}

func readAzureCredential(dir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- Fixed file names under the credentials mount.
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Azure %s from the storage Secret: %w", name, err)
	}
	return strings.TrimSpace(string(data)), nil
}

func backupCredentialsPath() string {
	credsPath := constants.PathBackupCredentials
	if envPath := strings.TrimSpace(os.Getenv(constants.EnvBackupCredentialsPath)); envPath != "" {
		credsPath = envPath
	}
	return credsPath
}

// validatePath ensures a file path is within the base directory and doesn't contain path traversal.
func validatePath(baseDir, filePath string) (string, error) {
	cleanBase := filepath.Clean(baseDir)
	cleanPath := filepath.Clean(filePath)

	relPath, err := filepath.Rel(cleanBase, cleanPath)
	if err != nil {
		return "", fmt.Errorf("invalid path %q relative to base %q: %w", filePath, baseDir, err)
	}
	if strings.HasPrefix(relPath, "..") {
		return "", fmt.Errorf("path %q attempts to escape base directory %q", filePath, baseDir)
	}

	return cleanPath, nil
}

// loadStorageCredentials loads S3 credentials from the mounted directory.
func loadStorageCredentials(credsPath string) (*blobstore.Credentials, error) {
	creds := &blobstore.Credentials{}

	cleanCredsPath, err := validatePath("/", credsPath)
	if err != nil {
		return nil, fmt.Errorf("invalid credentials path: %w", err)
	}
	if _, err := os.Stat(cleanCredsPath); os.IsNotExist(err) {
		return nil, nil
	}

	accessKeyPath := filepath.Join(cleanCredsPath, "accessKeyId")
	validatedAccessKeyPath, err := validatePath(cleanCredsPath, accessKeyPath)
	if err != nil {
		return nil, fmt.Errorf("invalid access key path: %w", err)
	}
	if data, err := os.ReadFile(validatedAccessKeyPath); err == nil { // #nosec G304 -- Path validated under base directory
		creds.AccessKeyID = strings.TrimSpace(string(data))
	}

	secretKeyPath := filepath.Join(cleanCredsPath, "secretAccessKey")
	validatedSecretKeyPath, err := validatePath(cleanCredsPath, secretKeyPath)
	if err != nil {
		return nil, fmt.Errorf("invalid secret key path: %w", err)
	}
	if data, err := os.ReadFile(validatedSecretKeyPath); err == nil { // #nosec G304 -- Path validated under base directory
		creds.SecretAccessKey = strings.TrimSpace(string(data))
	}

	if (creds.AccessKeyID != "" && creds.SecretAccessKey == "") ||
		(creds.AccessKeyID == "" && creds.SecretAccessKey != "") {
		return nil, fmt.Errorf("both accessKeyId and secretAccessKey must be provided if using static credentials")
	}

	sessionTokenPath := filepath.Join(cleanCredsPath, "sessionToken")
	validatedSessionTokenPath, err := validatePath(cleanCredsPath, sessionTokenPath)
	if err != nil {
		return nil, fmt.Errorf("invalid session token path: %w", err)
	}
	if data, err := os.ReadFile(validatedSessionTokenPath); err == nil { // #nosec G304 -- Path validated under base directory
		creds.SessionToken = strings.TrimSpace(string(data))
	}

	region, err := loadStorageRegion(cleanCredsPath)
	if err != nil {
		return nil, err
	}
	creds.Region = region

	caCertPath := filepath.Join(cleanCredsPath, "caCert")
	validatedCACertPath, err := validatePath(cleanCredsPath, caCertPath)
	if err != nil {
		return nil, fmt.Errorf("invalid CA cert path: %w", err)
	}
	if data, err := os.ReadFile(validatedCACertPath); err == nil { // #nosec G304 -- Path validated under base directory
		creds.CACert = data
	}

	if creds.AccessKeyID == "" && creds.SecretAccessKey == "" {
		return nil, nil
	}

	return creds, nil
}
