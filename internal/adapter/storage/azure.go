// Package storage provides cloud-agnostic object storage interfaces and implementations
// for backup operations in the OpenBao Operator.
//
// This file contains Azure Blob Storage implementation using Go CDK.
package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"gocloud.dev/blob/azureblob"

	"github.com/kubebao/openbao-operator/internal/platform/cryptopolicy"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

// AzureClientConfig holds configuration for Azure Blob Storage.
type AzureClientConfig struct {
	// StorageAccount is the Azure storage account name.
	StorageAccount string
	// Container is the blob container name.
	Container string
	// Endpoint is an optional complete Blob service URL.
	// Azurite URLs must include the storage account path, for example http://azurite:10000/devstoreaccount1.
	Endpoint string
	// AccountKey is the storage account access key (optional if using managed identity).
	AccountKey string
	// ConnectionString is an optional full connection string (takes precedence over AccountKey).
	ConnectionString string
	// UseManagedIdentity enables Azure Managed Identity / DefaultAzureCredential.
	UseManagedIdentity bool
	// ManagedIdentityClientID optionally selects a user-assigned managed identity.
	ManagedIdentityClientID string
	// RequireHTTPS requires verified HTTPS for all Blob requests.
	RequireHTTPS bool
	// InsecureSkipVerify allows skipping TLS verification (useful for emulators).
	InsecureSkipVerify bool
	// CACert adds trust roots for shared-key and connection-string requests.
	CACert []byte
	// EnsureExists optionally creates the container if it does not exist.
	EnsureExists bool
	// ValidateEndpointRequests rejects request-time redirects or DNS results to local or metadata-adjacent destinations.
	ValidateEndpointRequests bool
}

// OpenAzureContainer opens an Azure blob container using Go CDK.
// It returns a BlobStore interface that provides standardized blob operations.
func OpenAzureContainer(ctx context.Context, cfg AzureClientConfig) (blobstore.BlobStore, error) {
	if cfg.Container == "" {
		return nil, fmt.Errorf("container is required")
	}
	if cfg.StorageAccount == "" && cfg.ConnectionString == "" {
		if cfg.UseManagedIdentity {
			return nil, fmt.Errorf("storage account is required when using managed identity")
		}
		return nil, fmt.Errorf("storage account or connection string is required")
	}

	if cfg.Endpoint == "" {
		cfg.Endpoint = fmt.Sprintf("https://%s.blob.core.windows.net", cfg.StorageAccount)
	}
	httpClient, err := buildAzureHTTPClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build Azure HTTP client: %w", err)
	}
	store, err := openAzureBucket(ctx, cfg, httpClient)
	if !cfg.RequireHTTPS {
		return store, err
	}
	if err != nil {
		return nil, azureOperationError(err)
	}
	return azureHTTPSStore{store}, nil
}

func openAzureBucket(ctx context.Context, cfg AzureClientConfig, httpClient *http.Client) (blobstore.BlobStore, error) {
	clientOpts := &azblob.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Transport: httpClient,
		},
	}
	if cfg.RequireHTTPS {
		clientOpts.Transport = azureHTTPSOnlyClient{httpClient}
	}

	var containerClient *container.Client

	if cfg.ConnectionString != "" {
		// Use connection string (includes account key)
		serviceClient, err := azblob.NewClientFromConnectionString(cfg.ConnectionString, clientOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure client from connection string: %w", err)
		}
		containerClient = serviceClient.ServiceClient().NewContainerClient(cfg.Container)
	} else if cfg.AccountKey != "" {
		// Use shared key credential
		cred, err := azblob.NewSharedKeyCredential(cfg.StorageAccount, cfg.AccountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure shared key credential: %w", err)
		}

		serviceClient, err := azblob.NewClientWithSharedKeyCredential(cfg.Endpoint, cred, clientOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure client: %w", err)
		}
		containerClient = serviceClient.ServiceClient().NewContainerClient(cfg.Container)
	} else if cfg.UseManagedIdentity {
		// Managed identity / DefaultAzureCredential
		var cred azcore.TokenCredential
		var err error
		credentialClientOptions := azcore.ClientOptions{
			Transport: newCredentialHTTPClient(),
		}
		if cfg.ManagedIdentityClientID != "" {
			cred, err = azidentity.NewManagedIdentityCredential(&azidentity.ManagedIdentityCredentialOptions{
				ID:            azidentity.ClientID(cfg.ManagedIdentityClientID),
				ClientOptions: credentialClientOptions,
			})
		} else {
			cred, err = azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{
				ClientOptions: credentialClientOptions,
			})
		}
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure managed identity credential: %w", err)
		}

		serviceClient, err := azblob.NewClient(cfg.Endpoint, cred, clientOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure client: %w", err)
		}
		containerClient = serviceClient.ServiceClient().NewContainerClient(cfg.Container)
	} else {
		// Use default Azure credential (managed identity, environment, etc.)
		return nil, fmt.Errorf("azure credentials not provided")
	}

	// Check the SDK's effective URL, including URLs resolved from the connection string.
	if cfg.RequireHTTPS {
		endpoint, err := url.Parse(containerClient.URL())
		if err != nil || !isAzureHTTPSEndpoint(endpoint) {
			return nil, errAzureHTTPSRequired
		}
	}

	// Open container using Go CDK azureblob driver
	bucket, err := azureblob.OpenBucket(ctx, containerClient, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to open Azure container: %w", err)
	}

	wrapped := NewBucket(bucket)

	if cfg.EnsureExists {
		if err := ensureAzureContainer(ctx, containerClient); err != nil {
			_ = wrapped.Close()
			return nil, err
		}
	}

	return wrapped, nil
}

// Azure storage account names contain only lowercase ASCII letters and digits.
var azureStorageAccountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

func buildAzureHTTPClient(cfg AzureClientConfig) (*http.Client, error) {
	if cfg.RequireHTTPS && cfg.InsecureSkipVerify {
		return nil, fmt.Errorf("cannot disable Azure Blob certificate verification in the Hardened profile")
	}
	var origin bearerOrigin
	if cfg.ConnectionString == "" && cfg.AccountKey == "" && cfg.UseManagedIdentity {
		if !azureStorageAccountName.MatchString(cfg.StorageAccount) {
			return nil, fmt.Errorf("invalid Azure storage account name for bearer authentication")
		}
		account := cfg.StorageAccount + ".blob."
		var err error
		origin, err = selectBearerOrigin(cfg.Endpoint, cfg.InsecureSkipVerify, account+"core.windows.net",
			account+"core.usgovcloudapi.net", account+"core.chinacloudapi.cn")
		if err != nil {
			return nil, err
		}
		// Verify the provider's host using the executor's system trust store.
		cfg.CACert = nil
	}
	transport := newProviderHTTPTransport()

	certPool, err := x509.SystemCertPool()
	if err != nil || certPool == nil {
		certPool = x509.NewCertPool()
	}

	if len(cfg.CACert) > 0 {
		if !certPool.AppendCertsFromPEM(cfg.CACert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
		if err := cryptopolicy.ValidatePEMCertificates(cfg.CACert); err != nil {
			return nil, fmt.Errorf("CA key policy: %w", err)
		}
	}

	transport.TLSClientConfig = &tls.Config{
		RootCAs:            certPool,
		InsecureSkipVerify: cfg.InsecureSkipVerify, // #nosec G402 -- Intentional for emulator support
		MinVersion:         tls.VersionTLS12,
	}

	cryptopolicy.ConfigureTLS(transport.TLSClientConfig)
	client := &http.Client{
		Transport: transport,
		Timeout:   DefaultUploadTimeout,
	}
	applyStorageEndpointRequestGuard(client, transport, cfg.ValidateEndpointRequests)
	if cfg.RequireHTTPS {
		checkAddress := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			// Reject non-HTTPS redirects before the address guard resolves their hosts.
			if !isAzureHTTPSEndpoint(req.URL) {
				return errAzureHTTPSRequired
			}
			if checkAddress != nil {
				return checkAddress(req, via)
			}
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			return nil
		}
	}
	if origin != "" {
		client.Transport = bearerOriginTransport{origin: origin, next: transport}
	}
	return client, nil
}

var errAzureHTTPSRequired = errors.New("the Hardened profile requires an HTTPS Azure Blob endpoint")

func isAzureHTTPSEndpoint(endpoint *url.URL) bool {
	return endpoint != nil && endpoint.Scheme == "https" && endpoint.Hostname() != ""
}

type azureHTTPSOnlyClient struct {
	policy.Transporter
}

func (c azureHTTPSOnlyClient) Do(req *http.Request) (*http.Response, error) {
	if !isAzureHTTPSEndpoint(req.URL) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errAzureHTTPSRequired
	}
	resp, err := c.Transporter.Do(req)
	if errors.Is(err, errAzureHTTPSRequired) {
		// http.Client attaches the redirect URL to CheckRedirect errors. Do not
		// pass that URL, which can contain a SAS, to the SDK or executor logs.
		return nil, errAzureHTTPSRequired
	}
	return resp, err
}

func ensureAzureContainer(ctx context.Context, c *container.Client) error {
	_, err := c.Create(ctx, nil)
	if err == nil {
		return nil
	}

	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) {
		if respErr.StatusCode == http.StatusConflict {
			return nil
		}
	}
	return err
}
