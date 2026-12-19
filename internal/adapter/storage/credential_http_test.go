package storage

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCredentialHTTPClientKeepsStorageTLSSeparate(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	cert := server.Certificate()
	storageCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})

	tests := []struct {
		name        string
		buildClient func(bool) (*http.Client, error)
	}{
		{
			name: "S3",
			buildClient: func(skipVerify bool) (*http.Client, error) {
				return buildHTTPClient(storageCA, skipVerify, true)
			},
		},
		{
			name: "Azure Blob",
			buildClient: func(skipVerify bool) (*http.Client, error) {
				return buildAzureHTTPClient(AzureClientConfig{
					CACert:                   storageCA,
					InsecureSkipVerify:       skipVerify,
					ValidateEndpointRequests: true,
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credentialClient := newCredentialHTTPClient()
			credentialTLS := credentialClient.Transport.(*http.Transport).TLSClientConfig
			require.False(t, credentialTLS.InsecureSkipVerify)
			require.Nil(t, credentialTLS.RootCAs, "a nil pool uses system trust")
			require.Equal(t, uint16(tls.VersionTLS12), credentialTLS.MinVersion)
			require.NotNil(t, credentialTLS.VerifyConnection, "the project TLS key policy still applies")
			require.Nil(t, credentialClient.CheckRedirect, "the storage endpoint guard does not apply to identity endpoints")

			verifiedStorage, err := tt.buildClient(false)
			require.NoError(t, err)
			storageTLS := verifiedStorage.Transport.(*http.Transport).TLSClientConfig
			require.NotNil(t, storageTLS.RootCAs)
			_, err = cert.Verify(x509.VerifyOptions{Roots: storageTLS.RootCAs})
			require.NoError(t, err, "the storage client keeps the configured CA")
			require.False(t, storageTLS.InsecureSkipVerify)
			require.NotNil(t, verifiedStorage.CheckRedirect)

			emulatorStorage, err := tt.buildClient(true)
			require.NoError(t, err)
			require.True(t, emulatorStorage.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify)
			require.False(t, credentialTLS.InsecureSkipVerify, "storage settings do not change credential TLS")
		})
	}
}
