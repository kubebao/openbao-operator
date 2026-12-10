package storage

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAzureContainer_Validation(t *testing.T) {
	tests := []struct {
		name        string
		config      AzureClientConfig
		wantErr     bool
		errContains string
	}{
		{
			name:        "Empty Config",
			config:      AzureClientConfig{},
			wantErr:     true,
			errContains: "container is required",
		},
		{
			name: "Missing Account and Connection String",
			config: AzureClientConfig{
				Container: "test-container",
			},
			wantErr:     true,
			errContains: "storage account or connection string is required",
		},
		{
			name: "Managed Identity Missing Storage Account",
			config: AzureClientConfig{
				Container:          "test-container",
				UseManagedIdentity: true,
			},
			wantErr:     true,
			errContains: "storage account is required when using managed identity",
		},
		{
			name: "Valid Connection String",
			config: AzureClientConfig{
				Container:        "test-container",
				ConnectionString: "DefaultEndpointsProtocol=https;AccountName=test;AccountKey=U29tZUtleQ==;EndpointSuffix=core.windows.net",
				EnsureExists:     false, // Prevent network call
			},
			wantErr: false,
		},
		{
			name: "Valid Shared Key",
			config: AzureClientConfig{
				Container:      "test-container",
				StorageAccount: "testaccount",
				AccountKey:     "U29tZUtleQ==", // Base64 encoded "SomeKey"
				EnsureExists:   false,          // Prevent network call
			},
			wantErr: false,
		},
		{
			name: "Valid Managed Identity With Client ID",
			config: AzureClientConfig{
				Container:               "test-container",
				StorageAccount:          "testaccount",
				UseManagedIdentity:      true,
				ManagedIdentityClientID: "client-id",
				EnsureExists:            false, // Prevent network call
			},
			wantErr: false,
		},
		{
			name: "Valid Emulator Config (Azurite)",
			config: AzureClientConfig{
				Container:          "test-container",
				StorageAccount:     "devstoreaccount1",
				AccountKey:         "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==", // Azurite default key
				Endpoint:           "http://127.0.0.1:10000/devstoreaccount1",
				InsecureSkipVerify: true,
				EnsureExists:       false,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := OpenAzureContainer(ctx, tt.config)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				assert.Nil(t, store)
			} else {
				// We expect success for client creation validation
				// Note: Real network failures might still occur if EnsureExists was true
				require.NoError(t, err)
				require.NotNil(t, store)
				_ = store.Close()
			}
		})
	}
}

func TestOpenAzureContainer_RequiresHTTPSForEffectiveEndpoint(t *testing.T) {
	const connectionCredentials = "AccountName=test;AccountKey=U29tZUtleQ==;"
	for _, tt := range []struct {
		name             string
		endpoint         string
		connectionString string
		reject           bool
	}{
		{name: "default service endpoint"},
		{name: "explicit HTTPS endpoint", endpoint: "https://blob.example.test"},
		{name: "explicit HTTP endpoint", endpoint: "http://blob.example.test", reject: true},
		{
			name:             "connection string supplies HTTPS",
			connectionString: connectionCredentials + "BlobEndpoint=https://blob.example.test",
		},
		{
			name:             "connection string takes precedence over configured HTTPS",
			endpoint:         "https://blob.example.test",
			connectionString: connectionCredentials + "BlobEndpoint=http://blob.example.test",
			reject:           true,
		},
		{
			name:             "connection string derives HTTPS endpoint",
			connectionString: connectionCredentials + "DefaultEndpointsProtocol=https",
		},
		{
			name:             "connection string derives HTTP endpoint",
			connectionString: connectionCredentials + "DefaultEndpointsProtocol=http",
			reject:           true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Client construction does not contact the endpoint.
			store, err := OpenAzureContainer(t.Context(), AzureClientConfig{
				StorageAccount:   "test",
				Container:        "snapshots",
				AccountKey:       "U29tZUtleQ==",
				Endpoint:         tt.endpoint,
				ConnectionString: tt.connectionString,
				RequireHTTPS:     true,
			})
			if tt.reject {
				require.ErrorIs(t, err, errAzureHTTPSRequired)
				require.Nil(t, store)
				return
			}
			require.NoError(t, err)
			require.NoError(t, store.Close())
		})
	}
}

func TestBuildAzureHTTPClient(t *testing.T) {
	tests := []struct {
		name    string
		config  AzureClientConfig
		wantErr bool
	}{
		{
			name:   "Default Config",
			config: AzureClientConfig{},
		},
		{
			name: "Insecure Skip Verify",
			config: AzureClientConfig{
				InsecureSkipVerify: true,
			},
		},
		{
			name: "HTTPS policy requires certificate verification",
			config: AzureClientConfig{
				RequireHTTPS:       true,
				InsecureSkipVerify: true,
			},
			wantErr: true,
		},
		{
			name: "Invalid CA Cert",
			config: AzureClientConfig{
				CACert: []byte("invalid-cert"),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := buildAzureHTTPClient(tt.config)
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, client)
			} else {
				require.NoError(t, err)
				require.NotNil(t, client)
			}
		})
	}
}

func TestAzureHTTPClient_RequiresHTTPSForRedirects(t *testing.T) {
	client, err := buildAzureHTTPClient(AzureClientConfig{RequireHTTPS: true, ValidateEndpointRequests: true})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://blob.example.test", nil)
	require.NoError(t, err)
	require.ErrorIs(t, client.CheckRedirect(req, nil), errAzureHTTPSRequired)

	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "https://192.0.2.1", nil)
	require.NoError(t, err)
	require.NoError(t, client.CheckRedirect(req, nil))
	require.ErrorContains(t, client.CheckRedirect(req, make([]*http.Request, 10)), "stopped after 10 redirects")
}

func TestAzureHTTPSOnlyClient_DoesNotExposeRejectedURL(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://blob.example.test", nil)
	require.NoError(t, err)
	errOrdinary := errors.New("request failed")
	for _, tt := range []struct {
		name         string
		transportErr error
		want         error
	}{
		{
			name: "HTTPS policy error",
			transportErr: &url.Error{
				Op: "Get", URL: "http://blob.example.test?query=placeholder", Err: errAzureHTTPSRequired,
			},
			want: errAzureHTTPSRequired,
		},
		{name: "unrelated error", transportErr: errOrdinary, want: errOrdinary},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := azureHTTPSOnlyClient{azureTestTransporter(func(*http.Request) (*http.Response, error) {
				return nil, tt.transportErr
			})}
			resp, err := client.Do(req)
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
			}
			require.Equal(t, tt.want, err)
			require.Nil(t, resp)
		})
	}

	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://blob.example.test", nil)
	require.NoError(t, err)
	// No underlying transport is needed to reject the initial request.
	resp, err := (azureHTTPSOnlyClient{}).Do(req)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	require.ErrorIs(t, err, errAzureHTTPSRequired)
	require.Nil(t, resp)
}

type azureTestTransporter func(*http.Request) (*http.Response, error)

func (f azureTestTransporter) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}
