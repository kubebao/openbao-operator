package auth

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/rest"

	"github.com/kubebao/openbao-operator/internal/platform/cryptopolicy"
)

const (
	defaultOIDCHTTPTimeout = 10 * time.Second
	// An API discovery request, advertised JWKS, issuer discovery and JWKS, and
	// the API fallback can each consume their individual request timeout.
	oidcDiscoveryTimeout = 5 * defaultOIDCHTTPTimeout
)

func issuerJWKSRediscoveryURL(ctx context.Context, issuerURL string) (string, bool) {
	if parseOIDCOrigin(issuerURL) == "" {
		return "", false
	}

	wellKnownURL := strings.TrimRight(issuerURL, "/") + oidcWellKnownConfigurationPath
	transport := cryptopolicy.NewHTTPTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: defaultOIDCHTTPTimeout, CheckRedirect: checkPublicOIDCRedirect}
	oidcConfig, err := fetchOIDCWellKnown(ctx, client, wellKnownURL)
	if err != nil || oidcConfig == nil || oidcConfig.Issuer != issuerURL || oidcConfig.JWKSURI == "" {
		return "", false
	}

	if isHTTPSOIDCURL(issuerURL) && !isHTTPSOIDCURL(oidcConfig.JWKSURI) {
		return "", false
	}
	return oidcConfig.JWKSURI, true
}

func clusterTransportJWKSConfig(cfg *rest.Config, jwksURL string) string {
	if cfg == nil || jwksURL == "" {
		return ""
	}

	jwks, err := url.Parse(jwksURL)
	if err != nil || jwks.Scheme == "" || jwks.Host == "" {
		return ""
	}
	if jwks.Scheme != oidcHTTPSScheme {
		return ""
	}

	if len(cfg.CAData) > 0 {
		return string(cfg.CAData)
	}
	if caFile := strings.TrimSpace(cfg.CAFile); caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err == nil {
			return string(caPEM)
		}
	}
	caPEM, err := os.ReadFile(serviceAccountCAPath)
	if err != nil {
		return ""
	}
	return string(caPEM)
}

func canonicalClusterDiscoveryURL(baseURL string) string {
	if baseURL == "" {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: base.Scheme, Host: base.Host}).String()
}

// Bootstrap on 0.7 compares URL hosts including any explicit port. HTTP
// authorization uses sameOIDCOrigin, which compares effective ports instead.
func sameOIDCSchemeAndHost(leftURL, rightURL string) bool {
	left, err := url.Parse(leftURL)
	if err != nil {
		return false
	}
	right, err := url.Parse(rightURL)
	if err != nil {
		return false
	}
	origin := oidcOrigin(left)
	return origin != "" && origin == oidcOrigin(right) && strings.EqualFold(left.Host, right.Host)
}

func standardClusterJWKSURL(baseURL, jwksURL string) (string, bool) {
	if baseURL == "" || jwksURL == "" {
		return "", false
	}

	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", false
	}
	jwks, err := url.Parse(jwksURL)
	if err != nil || jwks.Scheme == "" || jwks.Host == "" {
		return "", false
	}
	if !isStandardKubernetesJWKSURL(jwksURL) {
		return "", false
	}

	return base.ResolveReference(&url.URL{
		Path:     jwks.Path,
		RawQuery: jwks.RawQuery,
	}).String(), true
}

func isStandardKubernetesJWKSURL(jwksURL string) bool {
	if jwksURL == "" {
		return false
	}
	jwks, err := url.Parse(jwksURL)
	if err != nil {
		return false
	}
	switch jwks.Path {
	case kubernetesOIDCJWKSPath, legacyOIDCJWKSPath:
		return true
	default:
		return false
	}
}
