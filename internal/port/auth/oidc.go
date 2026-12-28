package auth

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/rest"
)

var (
	// ErrDiscoveryContentInvalid indicates OIDC discovery or JWKS content was syntactically valid enough to fetch
	// but semantically unusable for JWT bootstrap.
	ErrDiscoveryContentInvalid = errors.New("OIDC discovery content invalid")
	// ErrDiscoveryServerInvalid indicates that the configured server cannot be used for authenticated discovery.
	ErrDiscoveryServerInvalid = errors.New("expected an HTTPS Kubernetes API server with an optional path prefix")
	// ErrDiscoveryOrigin indicates an attempted redirect outside the authenticated API origin or prefix.
	ErrDiscoveryOrigin = errors.New("authenticated Kubernetes OIDC requests must stay on the API server origin")
)

// DiscoveryEndpoint identifies the request and transport, independent of the
// URL advertised by an issuer. A public request can use an API-like path.
type DiscoveryEndpoint uint8

const (
	KubernetesIssuer DiscoveryEndpoint = iota + 1
	KubernetesJWKS
	ExternalJWKS
	PublicIssuer
	RediscoveredJWKS
	KubernetesJWKSFallback
)

func (e DiscoveryEndpoint) String() string {
	switch e {
	case KubernetesIssuer:
		return "Kubernetes API issuer discovery"
	case KubernetesJWKS:
		return "Kubernetes API JWKS"
	case ExternalJWKS:
		return "external JWKS publisher"
	case PublicIssuer:
		return "public issuer rediscovery"
	case RediscoveredJWKS:
		return "public JWKS publisher after issuer rediscovery"
	case KubernetesJWKSFallback:
		return "Kubernetes API JWKS fallback"
	default:
		return "OIDC discovery endpoint"
	}
}

// UsesKubernetesAuth reports whether the request used the authenticated API client.
func (e DiscoveryEndpoint) UsesKubernetesAuth() bool {
	return e == KubernetesIssuer || e == KubernetesJWKS || e == KubernetesJWKSFallback
}

// DiscoveryError keeps URLs, response content and transport details out of
// logs and status. Callers can still inspect the cause with errors.Is/As.
type DiscoveryError struct {
	Endpoint   DiscoveryEndpoint
	StatusCode int
	Err        error
}

func (e *DiscoveryError) Error() string {
	switch {
	case e.StatusCode != 0:
		return fmt.Sprintf("%s returned HTTP %d", e.Endpoint, e.StatusCode)
	case errors.Is(e.Err, ErrDiscoveryContentInvalid):
		return e.Endpoint.String() + " returned invalid content"
	case errors.Is(e.Err, ErrDiscoveryServerInvalid):
		return e.Endpoint.String() + ": " + ErrDiscoveryServerInvalid.Error()
	case errors.Is(e.Err, ErrDiscoveryOrigin):
		return e.Endpoint.String() + ": " + ErrDiscoveryOrigin.Error()
	case errors.Is(e.Err, context.DeadlineExceeded):
		return e.Endpoint.String() + " request timed out"
	default:
		return e.Endpoint.String() + " request failed"
	}
}

func (e *DiscoveryError) Unwrap() error { return e.Err }

// HTTPStatusCode returns zero when discovery failed without an HTTP status.
func (e *DiscoveryError) HTTPStatusCode() int { return e.StatusCode }

// OIDCConfig contains discovered issuer and JWT validation material for
// operator bootstrap. OIDCDiscoveryURL is preferred for dynamic verification
// and key rotation; JWKSURL and JWKSKeys are retained as compatibility
// fallbacks when a discovery URL cannot be determined safely.
type OIDCConfig struct {
	IssuerURL          string
	OIDCDiscoveryURL   string
	OIDCDiscoveryCAPEM string
	JWKSURL            string
	JWKSCAPEM          string
	JWKSKeys           []string
}

// DiscoverConfigFunc discovers OIDC configuration for a Kubernetes API server.
type DiscoverConfigFunc func(ctx context.Context, cfg *rest.Config, baseURL string) (*OIDCConfig, error)

// DiscoveryStatusCodeFunc extracts HTTP status codes from discovery failures.
type DiscoveryStatusCodeFunc func(err error) (int, bool)

type httpStatusCoder interface {
	error
	HTTPStatusCode() int
}

// DiscoveryStatusCode extracts an HTTP status code from an OIDC discovery error when available.
func DiscoveryStatusCode(err error) (int, bool) {
	var statusErr httpStatusCoder
	if errors.As(err, &statusErr) {
		code := statusErr.HTTPStatusCode()
		return code, code != 0
	}
	return 0, false
}
