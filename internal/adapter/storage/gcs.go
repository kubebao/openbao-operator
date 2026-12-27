// Package storage provides cloud-agnostic object storage interfaces and implementations
// for backup operations in the OpenBao Operator.
//
// This file contains Google Cloud Storage implementation using Go CDK.
package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"gocloud.dev/blob/gcsblob"
	"gocloud.dev/gcp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"

	"github.com/kubebao/openbao-operator/internal/platform/cryptopolicy"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

const (
	gcsRWScope     = "https://www.googleapis.com/auth/devstorage.read_write"
	gcsStorageHost = "storage.googleapis.com"
)

// Token exchanges use system trust and the same TLS policy as object requests.
// Storage emulator settings must not weaken authentication to Google endpoints.
var gcsCredentialHTTPClient = &http.Client{Transport: cryptopolicy.NewHTTPTransport()}

// GCSClientConfig holds configuration for Google Cloud Storage.
type GCSClientConfig struct {
	// Bucket is the GCS bucket name.
	Bucket string
	// Project is the GCP project ID (optional if using ADC).
	Project string
	// Endpoint is an optional custom endpoint (useful for fake-gcs-server).
	Endpoint string
	// CredentialsJSON is the mounted service account key. Leave it empty for ADC.
	// Mounted keys can exchange tokens only at Google's standard token endpoint.
	CredentialsJSON []byte
	// UseEmulator disables authentication and requires a custom Endpoint.
	UseEmulator bool
	// InsecureSkipVerify allows skipping TLS verification (useful for emulators).
	InsecureSkipVerify bool
	// CACert adds trust roots for anonymous emulator requests.
	CACert []byte
	// EnsureExists optionally validates/creates the bucket (requires Project for create).
	EnsureExists bool
	// ValidateEndpointRequests rejects request-time redirects or DNS results to local or metadata-adjacent destinations.
	ValidateEndpointRequests bool
}

// OpenGCSBucket opens a GCS bucket using Go CDK.
// It returns a BlobStore interface that provides standardized blob operations.
//
// Authenticated requests stay on the selected Google Storage origin. Emulators use
// anonymous access and require an explicit endpoint.
func OpenGCSBucket(ctx context.Context, cfg GCSClientConfig) (blobstore.BlobStore, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("bucket is required")
	}
	if cfg.UseEmulator && cfg.Endpoint == "" {
		return nil, fmt.Errorf("endpoint is required when useEmulator is true")
	}

	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://" + gcsStorageHost
	}
	client, err := newGCSBucketHTTPClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	clientOpts := []option.ClientOption{option.WithEndpoint(normalizeGCSEndpoint(cfg.Endpoint))}
	if cfg.UseEmulator {
		clientOpts = append(clientOpts, option.WithoutAuthentication())
	} else {
		clientOpts = append(clientOpts, option.WithScopes(gcsRWScope))
	}

	// Supply the client explicitly because Go CDK can substitute http.DefaultClient
	// when STORAGE_EMULATOR_HOST is present.
	clientOpts = append(clientOpts, option.WithHTTPClient(&client.Client))
	bucket, err := gcsblob.OpenBucket(ctx, client, cfg.Bucket, &gcsblob.Options{ClientOptions: clientOpts})
	if err != nil {
		return nil, fmt.Errorf("failed to open GCS bucket: %w", err)
	}

	wrapped := NewBucket(bucket)

	if cfg.EnsureExists {
		if err := ensureGCSBucket(ctx, cfg, wrapped); err != nil {
			_ = wrapped.Close()
			return nil, err
		}
	}

	return wrapped, nil
}

func newGCSBucketHTTPClient(ctx context.Context, cfg GCSClientConfig) (*gcp.HTTPClient, error) {
	var origin bearerOrigin
	if !cfg.UseEmulator {
		var err error
		origin, err = selectBearerOrigin(cfg.Endpoint, cfg.InsecureSkipVerify, gcsStorageHost, "storage.mtls.googleapis.com")
		if err != nil {
			return nil, err
		}
		// The storage target cannot supply trust roots for a cloud bearer token.
		cfg.CACert = nil
	}
	httpClient, err := buildGCSHTTPClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %w", err)
	}
	if !cfg.UseEmulator {
		creds, err := buildGCSCredentials(ctx, cfg.CredentialsJSON, gcsCredentialHTTPClient)
		if err != nil {
			return nil, err
		}
		// Check the origin before OAuth obtains or attaches a token.
		httpClient.Transport = bearerOriginTransport{
			origin: origin,
			next:   &oauth2.Transport{Base: httpClient.Transport, Source: creds.TokenSource},
		}
	}
	return &gcp.HTTPClient{Client: *httpClient}, nil
}

func buildGCSCredentials(ctx context.Context, credsJSON []byte, client *http.Client) (*google.Credentials, error) {
	if len(credsJSON) > 0 {
		return mountedGCSCredentials(ctx, credsJSON, client.Transport)
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	adc, err := google.FindDefaultCredentials(ctx, gcsRWScope)
	if err != nil {
		return nil, fmt.Errorf("failed to get GCS default credentials: %w", err)
	}
	return adc, nil
}

func buildGCSHTTPClient(cfg GCSClientConfig) (*http.Client, error) {
	transport := &http.Transport{
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   false,
		MaxIdleConns:        10,
		IdleConnTimeout:     90 * time.Second,
	}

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

	tlsConfig := &tls.Config{
		RootCAs:            certPool,
		InsecureSkipVerify: cfg.InsecureSkipVerify, // #nosec G402 -- Intentional for emulator support
		MinVersion:         tls.VersionTLS12,
	}
	cryptopolicy.ConfigureTLS(tlsConfig)
	transport.TLSClientConfig = tlsConfig

	// The executor context bounds the entire GCS transfer, including streaming reads.
	client := &http.Client{Transport: transport}
	applyStorageEndpointRequestGuard(client, transport, cfg.ValidateEndpointRequests)
	return client, nil
}

func ensureGCSBucket(ctx context.Context, cfg GCSClientConfig, b *Bucket) error {
	var sc *storage.Client
	if !b.bucket.As(&sc) || sc == nil {
		return fmt.Errorf("failed to access underlying GCS client")
	}

	_, err := sc.Bucket(cfg.Bucket).Attrs(ctx)
	if err == nil {
		return nil
	}

	if !errors.Is(err, storage.ErrBucketNotExist) {
		return fmt.Errorf("failed to check GCS bucket %q: %w", cfg.Bucket, err)
	}

	if cfg.Project == "" {
		return fmt.Errorf("gcs bucket %q does not exist and project is not set for creation: %w", cfg.Bucket, err)
	}

	// Attempt to create the bucket if it does not exist.
	if err := sc.Bucket(cfg.Bucket).Create(ctx, cfg.Project, nil); err != nil {
		return fmt.Errorf("failed to create GCS bucket %q: %w", cfg.Bucket, err)
	}
	return nil
}

func normalizeGCSEndpoint(endpoint string) string {
	if endpoint == "" {
		return endpoint
	}
	if !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	// Ensure we hit the storage API path expected by google client.
	if !strings.HasSuffix(endpoint, "/storage/v1/") && !strings.Contains(endpoint, "/storage/v1/") {
		endpoint = strings.TrimSuffix(endpoint, "/") + "/storage/v1/"
	}
	return endpoint
}
