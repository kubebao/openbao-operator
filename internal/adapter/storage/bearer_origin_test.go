package storage

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestGCSBearerEndpoint(t *testing.T) {
	creds := generateTestServiceAccountJSON(t)
	for _, endpoint := range []string{"", "https://STORAGE.GOOGLEAPIS.COM:443", "https://storage.mtls.googleapis.com/storage/v1/"} {
		store, err := OpenGCSBucket(t.Context(), GCSClientConfig{
			Bucket: "snapshots", Endpoint: endpoint, CredentialsJSON: creds,
		})
		require.NoError(t, err)
		require.NoError(t, store.Close())
	}
	for _, cfg := range []GCSClientConfig{
		{Endpoint: "https://storage.example"},
		{Endpoint: "https://storage.googleapis.com.example"},
		{Endpoint: "https://storage.googleapis.com:444"},
		{Endpoint: "http://storage.googleapis.com"},
		{Endpoint: "https://user@storage.googleapis.com"},
		{InsecureSkipVerify: true},
	} {
		cfg.Bucket = "snapshots"
		cfg.CredentialsJSON = []byte("invalid credentials")
		_, err := OpenGCSBucket(t.Context(), cfg)
		require.ErrorIs(t, err, errStorageBearerOrigin, "validate the endpoint before obtaining credentials")
	}
}

func TestAzureBearerEndpoint(t *testing.T) {
	for _, clientID := range []string{"", "user-assigned-client"} {
		cfg := AzureClientConfig{Container: "snapshots", StorageAccount: "testaccount",
			UseManagedIdentity: true, ManagedIdentityClientID: clientID}
		for _, endpoint := range []string{"", "https://testaccount.blob.core.usgovcloudapi.net",
			"https://testaccount.blob.core.chinacloudapi.cn:443"} {
			cfg.Endpoint = endpoint
			store, err := OpenAzureContainer(t.Context(), cfg)
			require.NoError(t, err)
			require.NoError(t, store.Close())
		}
		for _, endpoint := range []string{"https://storage.example", "https://otheraccount.blob.core.windows.net",
			"http://testaccount.blob.core.windows.net", "https://testaccount.blob.core.windows.net:8443"} {
			cfg.Endpoint = endpoint
			_, err := OpenAzureContainer(t.Context(), cfg)
			require.ErrorIs(t, err, errStorageBearerOrigin)
		}
		cfg.Endpoint = ""
		cfg.InsecureSkipVerify = true
		_, err := OpenAzureContainer(t.Context(), cfg)
		require.ErrorIs(t, err, errStorageBearerOrigin)
	}
	cfg := AzureClientConfig{Container: "snapshots", StorageAccount: "invalid/account", UseManagedIdentity: true}
	_, err := OpenAzureContainer(t.Context(), cfg)
	require.ErrorContains(t, err, "invalid Azure storage account")
}

func TestBearerOriginTrustUsesSystemRoots(t *testing.T) {
	targetCA := generateTestCACert(t)
	block, _ := pem.Decode(targetCA)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	gcsClient, err := newGCSBucketHTTPClient(t.Context(), GCSClientConfig{
		Endpoint: "https://" + gcsStorageHost, CACert: targetCA, CredentialsJSON: generateTestServiceAccountJSON(t),
	})
	require.NoError(t, err)
	azureClient, err := buildAzureHTTPClient(AzureClientConfig{
		Endpoint: "https://testaccount.blob.core.windows.net", StorageAccount: "testaccount",
		UseManagedIdentity: true, CACert: targetCA,
	})
	require.NoError(t, err)
	for _, transport := range []http.RoundTripper{
		gcsClient.Transport.(bearerOriginTransport).next.(*oauth2.Transport).Base,
		azureClient.Transport.(bearerOriginTransport).next,
	} {
		config := transport.(*http.Transport).TLSClientConfig
		require.False(t, config.InsecureSkipVerify)
		_, err := cert.Verify(x509.VerifyOptions{Roots: config.RootCAs})
		require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
	}
}

type originTestTransport func(*http.Request) (*http.Response, error)

func (f originTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestBearerOriginOnRedirect(t *testing.T) {
	gcsClient, err := newGCSBucketHTTPClient(t.Context(), GCSClientConfig{
		Endpoint: "https://" + gcsStorageHost, CredentialsJSON: generateTestServiceAccountJSON(t),
	})
	require.NoError(t, err)
	t.Run("GCS", func(t *testing.T) {
		checkStorageRedirects(t, &gcsClient.Client, gcsStorageHost, true)
	})

	const azureHost = "testaccount.blob.core.windows.net"
	azureClient, err := buildAzureHTTPClient(AzureClientConfig{
		StorageAccount: "testaccount", UseManagedIdentity: true, Endpoint: "https://" + azureHost,
	})
	require.NoError(t, err)
	t.Run("Azure", func(t *testing.T) {
		checkStorageRedirects(t, azureClient, azureHost, false)
	})
}

func checkStorageRedirects(t *testing.T, client *http.Client, host string, gcsOAuth bool) {
	t.Helper()
	for _, tt := range []struct {
		location string
		allowed  bool
	}{
		{"/object", true},
		{"https://" + strings.ToUpper(host) + ":443/object", true},
		{"https://otheraccount.blob.core.windows.net/object", false},
		{"https://storage.mtls.googleapis.com/object", false},
		{"https://storage.example/object", false},
		{"http://" + host + "/object", false},
		{"https://" + host + ":8443/object", false},
		{"https://user@" + host + "/object", false},
	} {
		t.Run(tt.location, func(t *testing.T) {
			var calls int
			wire := originTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if gcsOAuth {
					require.Equal(t, "Bearer fixture", req.Header.Get("Authorization"))
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: http.NoBody, Request: req}
				if calls == 1 {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", tt.location)
				}
				return resp, nil
			})
			guard := client.Transport.(bearerOriginTransport)
			if gcsOAuth {
				// Replace only token acquisition and network I/O in the real client stack.
				auth := guard.next.(*oauth2.Transport)
				auth.Source = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture"})
				auth.Base = wire
			} else {
				guard.next = wire
			}
			client.Transport = guard
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/start", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			if tt.allowed {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, 2, calls)
			} else {
				require.ErrorIs(t, err, errStorageBearerOrigin)
				require.Equal(t, 1, calls, "the redirected request must not reach the transport")
			}
		})
	}
}
