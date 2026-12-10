package storage

import (
	"crypto/tls"
	"net/http"
	"time"

	"github.com/kubebao/openbao-operator/internal/platform/cryptopolicy"
)

// newCredentialHTTPClient uses system trust independently of the storage target.
// Credential providers can contact their own identity or metadata endpoints.
func newCredentialHTTPClient() *http.Client {
	transport := newProviderHTTPTransport()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	cryptopolicy.ConfigureTLS(transport.TLSClientConfig)
	return &http.Client{Transport: transport, Timeout: DefaultUploadTimeout}
}

func newProviderHTTPTransport() *http.Transport {
	return &http.Transport{
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        10,
		IdleConnTimeout:     90 * time.Second,
	}
}
