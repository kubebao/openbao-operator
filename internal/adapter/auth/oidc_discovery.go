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
	ctx, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()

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
	result := &portauth.OIDCConfig{IssuerURL: oidcConfig.Issuer}
	jwksURL := oidcConfig.JWKSURI
	if jwksURL == "" {
		return result, nil
	}

	advertised, err := fetchJWKS(ctx, cfg, baseURL, jwksURL)
	if err != nil || (isHTTPSOIDCURL(result.IssuerURL) && advertised.needsIssuerRediscovery(cfg, baseURL, jwksURL)) {
		if fallbackURL, ok := issuerJWKSRediscoveryURL(ctx, result.IssuerURL); ok {
			// Reuse the public lookup only for the exact URL confirmed by the issuer.
			set := advertised
			if set == nil || fallbackURL != jwksURL {
				set, err = fetchJWKSKeysPublic(ctx, fallbackURL)
			}
			if err == nil {
				result.JWKSKeys = set.keys
				result.OIDCDiscoveryURL = result.IssuerURL
				return result, nil
			}
		}
		// A custom path on the issuer origin selects discovery, so the keys
		// alone cannot validate the configuration that OpenBao will receive.
		if advertised != nil && sameOIDCOrigin(result.IssuerURL, jwksURL) && !isStandardKubernetesJWKSURL(jwksURL) {
			return result, fmt.Errorf("cannot verify the OIDC issuer document and signing keys for the custom JWKS path")
		}
	}
	if advertised != nil {
		result.JWKSKeys = advertised.keys
		selectOIDCKeySource(result, cfg, baseURL, jwksURL)
		return result, nil
	}
	if fallbackURL, ok := kubernetesJWKSFallbackURL(baseURL, jwksURL); ok {
		var keys []string
		keys, err = FetchJWKSKeys(ctx, cfg, baseURL, fallbackURL)
		if err == nil {
			result.JWKSKeys = keys
			result.OIDCDiscoveryURL = canonicalClusterDiscoveryURL(baseURL)
			result.OIDCDiscoveryCAPEM = clusterTransportJWKSConfig(cfg, fallbackURL)
			return result, nil
		}
	}
	return result, fmt.Errorf("failed to fetch JWKS keys: %w", err)
}

// Preserve the 0.7 bootstrap mode without giving external endpoints the API server CA.
// Fresh restores always need the observed keys, including when ordinary bootstrap uses a URL.
func selectOIDCKeySource(result *portauth.OIDCConfig, cfg *rest.Config, baseURL, jwksURL string) {
	apiOrigin := sameOIDCOrigin(baseURL, jwksURL)
	var apiCA string
	if isHTTPSOIDCURL(jwksURL) {
		apiCA = clusterTransportJWKSConfig(cfg, baseURL)
	}
	if apiCA != "" && isStandardKubernetesJWKSURL(jwksURL) {
		// A successful lookup with API trust used static keys on 0.7.
		if apiOrigin {
			result.OIDCDiscoveryURL = canonicalClusterDiscoveryURL(baseURL)
			result.OIDCDiscoveryCAPEM = apiCA
		}
		return
	}
	if sameOIDCOrigin(result.IssuerURL, jwksURL) {
		result.OIDCDiscoveryURL = result.IssuerURL
		return
	}
	if apiOrigin {
		result.JWKSURL = jwksURL
		result.JWKSCAPEM = apiCA
		return
	}
	// With system trust and the API as issuer, 0.7 uses the API's standard key URL.
	if sameOIDCOrigin(baseURL, result.IssuerURL) {
		if apiURL, ok := kubernetesJWKSFallbackURL(baseURL, jwksURL); ok {
			result.JWKSURL = apiURL
			return
		}
	}
	// A custom JWKS endpoint on a separate host used the cluster bundle in 0.7.
	// Keep its URL for rotation only after independent HTTPS verification.
	if apiCA != "" {
		result.JWKSURL = jwksURL
		result.UsePublicJWKS = true
	}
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
