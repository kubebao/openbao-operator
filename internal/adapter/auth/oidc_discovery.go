package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"k8s.io/client-go/rest"

	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

type oidcWellKnownDocument struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

// DiscoverConfig fetches the Kubernetes OIDC issuer configuration from the Kubernetes API server.
// The controller leaves baseURL empty to use its selected HTTPS API server.
// An explicit baseURL designates the server that receives Kubernetes authentication.
func DiscoverConfig(ctx context.Context, cfg *rest.Config, baseURL string) (*portauth.OIDCConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()

	base, err := discoveryBase(cfg, baseURL)
	if err != nil {
		return nil, &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, Err: err}
	}
	wellKnownURL := base.api + oidcWellKnownConfigurationPath

	httpClient, err := newKubernetesOIDCClient(cfg, base.api)
	if err != nil {
		return nil, &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, Err: err}
	}
	oidcConfig, err := fetchOIDCWellKnown(ctx, httpClient, wellKnownURL, portauth.KubernetesIssuer)
	if err != nil {
		return nil, err
	}
	if oidcConfig.Issuer == "" {
		return nil, &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, Err: portauth.ErrDiscoveryContentInvalid}
	}
	if oidcConfig.JWKSURI == "" {
		return &portauth.OIDCConfig{IssuerURL: oidcConfig.Issuer}, nil
	}

	public := newPublicOIDCClient()
	defer public.CloseIdleConnections()
	return buildDiscoveredOIDCConfig(ctx, cfg, base, oidcConfig, public)
}

func buildDiscoveredOIDCConfig(
	ctx context.Context,
	cfg *rest.Config,
	base oidcDiscoveryBase,
	oidcConfig *oidcWellKnownDocument,
	public *http.Client,
) (*portauth.OIDCConfig, error) {
	result := &portauth.OIDCConfig{IssuerURL: oidcConfig.Issuer}
	jwksURL := base.keyRequestURL(oidcConfig.JWKSURI)
	useKubernetesAPI := isKubernetesOIDCEndpoint(base.api, jwksURL)
	var keys []string
	var err error
	if useKubernetesAPI {
		keys, err = FetchJWKSKeys(ctx, cfg, base.api, jwksURL)
	} else {
		keys, err = fetchJWKSKeysWithClient(ctx, public, jwksURL, portauth.ExternalJWKS)
	}
	if err == nil {
		result.JWKSKeys = keys
		// Publish only keys when the endpoint belongs to a public issuer or
		// a controller-only API proxy. The Pod might not reach either one.
		if base.workload != "" && useKubernetesAPI {
			ca := clusterTransportJWKSConfig(cfg, jwksURL)
			if ca != "" && isStandardKubernetesJWKSURL(jwksURL) {
				result.OIDCDiscoveryURL, result.OIDCDiscoveryCAPEM = base.workload, ca
			} else if sameOIDCOrigin(base.workload, oidcConfig.JWKSURI) {
				result.JWKSURL, result.JWKSCAPEM = oidcConfig.JWKSURI, ca
			}
		}
		return result, nil
	}

	// Keep the advertised key failure unless rediscovery supplies another key endpoint.
	if fallbackURL, ok := issuerJWKSRediscoveryURL(ctx, public, result.IssuerURL); ok {
		keys, err = fetchJWKSKeysWithClient(ctx, public, fallbackURL, portauth.RediscoveredJWKS)
		if err == nil {
			result.JWKSKeys = keys
			return result, nil
		}
	}
	if fallbackURL, ok := kubernetesJWKSFallbackURL(base.api, jwksURL); ok {
		keys, err = fetchJWKSKeys(ctx, cfg, base.api, fallbackURL, portauth.KubernetesJWKSFallback, public)
		if err == nil {
			result.JWKSKeys = keys
			ca := clusterTransportJWKSConfig(cfg, fallbackURL)
			if base.workload != "" {
				result.OIDCDiscoveryURL, result.OIDCDiscoveryCAPEM = base.workload, ca
			} else if ca == "" {
				result.OIDCDiscoveryURL = defaultKubernetesOIDCDiscoveryBaseURL
			}
			return result, nil
		}
	}
	return result, fmt.Errorf("failed to fetch JWKS keys: %w", err)
}

func fetchOIDCWellKnown(ctx context.Context, httpClient *http.Client, wellKnownURL string, endpoint portauth.DiscoveryEndpoint) (*oidcWellKnownDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnownURL, nil)
	if err != nil {
		return nil, &portauth.DiscoveryError{Endpoint: endpoint, Err: err}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &portauth.DiscoveryError{Endpoint: endpoint, Err: err}
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			_ = err
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, &portauth.DiscoveryError{Endpoint: endpoint, StatusCode: resp.StatusCode}
	}

	var oidcConfig oidcWellKnownDocument
	if err := decodeOIDCResponse(resp.Body, &oidcConfig); err != nil {
		return nil, &portauth.DiscoveryError{Endpoint: endpoint, Err: err}
	}

	return &oidcConfig, nil
}

// The JSON decoder can report unexpected EOF for a complete HTTP response
// containing incomplete JSON. Only the body reader knows if the transfer failed.
type oidcResponseReader struct {
	io.Reader
	readErr error
}

func (r *oidcResponseReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.readErr = err
	return n, err
}

func decodeOIDCResponse(body io.Reader, dst any) error {
	reader := &oidcResponseReader{Reader: body}
	err := json.NewDecoder(reader).Decode(dst)
	if reader.readErr != nil && !errors.Is(reader.readErr, io.EOF) {
		return reader.readErr
	}
	if err != nil {
		return portauth.ErrDiscoveryContentInvalid
	}
	return nil
}
