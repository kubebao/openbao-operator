package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiscoveryErrorSafeDetails(t *testing.T) {
	const private = "https://issuer.example/private?query=hidden"
	for _, tt := range []struct {
		name     string
		endpoint DiscoveryEndpoint
		code     int
		cause    error
		want     string
	}{
		{"status", KubernetesIssuer, http.StatusForbidden, errors.New(private), "Kubernetes API issuer discovery returned HTTP 403"},
		{"unknown endpoint", DiscoveryEndpoint(255), http.StatusUnauthorized, errors.New(private), "OIDC discovery endpoint returned HTTP 401"},
		{"content", ExternalJWKS, 0, fmt.Errorf("%w: %s", ErrDiscoveryContentInvalid, private), "external JWKS publisher returned invalid content"},
		{"transport", KubernetesJWKS, 0, &url.Error{Op: "Get", URL: private, Err: context.DeadlineExceeded}, "Kubernetes API JWKS request timed out"},
		{"request", PublicIssuer, 0, errors.New(private), "public issuer rediscovery request failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failure := &DiscoveryError{Endpoint: tt.endpoint, StatusCode: tt.code, Err: tt.cause}
			require.EqualError(t, failure, tt.want)
			wrapped := fmt.Errorf("discover: %w", failure)
			require.ErrorIs(t, wrapped, tt.cause)
			code, ok := DiscoveryStatusCode(wrapped)
			require.Equal(t, tt.code != 0, ok)
			require.Equal(t, tt.code, code)
		})
	}
}
