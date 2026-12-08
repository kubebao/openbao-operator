package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"k8s.io/client-go/rest"

	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

type oidcWellKnownDocument struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

// DiscoverConfig fetches the Kubernetes OIDC issuer configuration from the Kubernetes API server.
func DiscoverConfig(ctx context.Context, cfg *rest.Config, baseURL string) (*portauth.OIDCConfig, error) {
	if baseURL == "" {
		baseURL = defaultKubernetesOIDCDiscoveryBaseURL
	}
	wellKnownURL := baseURL + oidcWellKnownConfigurationPath

	httpClient, err := newKubernetesOIDCClient(cfg, baseURL)
	if err != nil {
		return nil, err
	}
	oidcConfig, err := fetchOIDCWellKnown(ctx, httpClient, wellKnownURL)
	if err != nil {
		return nil, err
	}
	if oidcConfig.Issuer == "" {
		return nil, fmt.Errorf("%w: OIDC config missing issuer", portauth.ErrDiscoveryContentInvalid)
	}

	return buildDiscoveredOIDCConfig(ctx, cfg, baseURL, oidcConfig)
}

func buildDiscoveredOIDCConfig(
	ctx context.Context,
	cfg *rest.Config,
	baseURL string,
	oidcConfig *oidcWellKnownDocument,
) (*portauth.OIDCConfig, error) {
	issuerURL := oidcConfig.Issuer
	var (
		jwksKeys       []string
		effective      string
		jwksCAPEM      string
		discoveryURL   string
		discoveryCAPEM string
	)

	if oidcConfig.JWKSURI != "" {
		jwksURL := oidcConfig.JWKSURI
		kubeFallbackURL, hasKubeFallback := kubernetesJWKSFallbackURL(baseURL, jwksURL)
		attempts := 1
		if parseOIDCOrigin(issuerURL) != "" {
			attempts++
		}
		if hasKubeFallback {
			attempts++
		}

		advertisedCtx, cancelAdvertised := oidcAttemptContext(ctx, attempts)
		keys, err := FetchJWKSKeys(advertisedCtx, cfg, baseURL, jwksURL)
		cancelAdvertised()
		if err == nil {
			jwksKeys = keys
			// The controller can reach endpoints that the OpenBao workload cannot.
			// Use externally fetched keys directly instead of requiring Pod egress.
			if sameOIDCOrigin(baseURL, jwksURL) {
				effective = jwksURL
				jwksCAPEM = clusterTransportJWKSConfig(cfg, jwksURL)
				if jwksCAPEM != "" && isStandardKubernetesJWKSURL(jwksURL) {
					discoveryURL = canonicalClusterDiscoveryURL(baseURL)
					discoveryCAPEM = jwksCAPEM
					effective, jwksCAPEM = "", ""
				}
			}
		}
		if err != nil {
			issuerAttempts := 1
			if hasKubeFallback {
				issuerAttempts++
			}
			issuerCtx, cancelIssuer := oidcAttemptContext(ctx, issuerAttempts)
			if fallbackURL, ok := issuerJWKSRediscoveryURL(issuerCtx, issuerURL); ok {
				keys, err = fetchJWKSKeysPublic(issuerCtx, fallbackURL)
				if err == nil {
					jwksKeys = keys
				}
			}
			cancelIssuer()
		}
		if err != nil && hasKubeFallback {
			keys, err = FetchJWKSKeys(ctx, cfg, baseURL, kubeFallbackURL)
			if err == nil {
				jwksKeys = keys
				discoveryURL = canonicalClusterDiscoveryURL(baseURL)
				discoveryCAPEM = clusterTransportJWKSConfig(cfg, kubeFallbackURL)
				effective = ""
				jwksCAPEM = ""
			}
		}
		if err != nil {
			return &portauth.OIDCConfig{
				IssuerURL:          issuerURL,
				OIDCDiscoveryURL:   "",
				OIDCDiscoveryCAPEM: "",
				JWKSURL:            "",
				JWKSCAPEM:          "",
				JWKSKeys:           nil,
			}, fmt.Errorf("failed to fetch JWKS keys: %w", err)
		}
	}

	return &portauth.OIDCConfig{
		IssuerURL:          issuerURL,
		OIDCDiscoveryURL:   discoveryURL,
		OIDCDiscoveryCAPEM: discoveryCAPEM,
		JWKSURL:            effective,
		JWKSCAPEM:          jwksCAPEM,
		JWKSKeys:           jwksKeys,
	}, nil
}

func fetchOIDCWellKnown(ctx context.Context, httpClient *http.Client, wellKnownURL string) (*oidcWellKnownDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnownURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create OIDC discovery request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch OIDC well-known endpoint: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			_ = err
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{URL: wellKnownURL, StatusCode: resp.StatusCode}
	}

	var oidcConfig oidcWellKnownDocument
	if err := json.NewDecoder(resp.Body).Decode(&oidcConfig); err != nil {
		return nil, fmt.Errorf("%w: failed to parse OIDC discovery document: %w", portauth.ErrDiscoveryContentInvalid, err)
	}

	return &oidcConfig, nil
}
