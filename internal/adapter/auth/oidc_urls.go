package auth

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"k8s.io/client-go/rest"

	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

const (
	defaultOIDCHTTPTimeout = 10 * time.Second
	// An API discovery request, advertised JWKS, issuer discovery and JWKS, and
	// the API fallback can each consume their individual request timeout.
	oidcDiscoveryTimeout = 5 * defaultOIDCHTTPTimeout
)

// Only the controller can assume that its configured API address is reachable.
// A workload in the cluster uses the Kubernetes Service instead.
type oidcDiscoveryBase struct {
	api         string
	workload    string
	explicit    bool
	proxyPrefix bool // The selected REST server includes a path prefix.
}

func discoveryBase(cfg *rest.Config, baseURL string) (oidcDiscoveryBase, error) {
	if cfg == nil || (baseURL == "" && cfg.Host == "") {
		return oidcDiscoveryBase{}, portauth.ErrDiscoveryServerInvalid
	}
	if baseURL != "" {
		baseURL = strings.TrimRight(baseURL, "/")
		return oidcDiscoveryBase{api: baseURL, workload: baseURL, explicit: true}, nil
	}
	api, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil || api.Scheme != oidcHTTPSScheme || oidcOrigin(api) == "" ||
		api.RawQuery != "" || api.ForceQuery || api.Fragment != "" || !validOIDCPath(api) {
		return oidcDiscoveryBase{}, portauth.ErrDiscoveryServerInvalid
	}
	base := oidcDiscoveryBase{
		api:         strings.TrimRight(api.String(), "/"),
		proxyPrefix: api.Path != "" && api.Path != "/",
	}
	// InClusterConfig uses the Service IP and port. Never select an API
	// from the environment or send controller requests to an assumed alias.
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	inCluster := host != "" && port != "" && api.Host == net.JoinHostPort(host, port)
	service := inCluster || sameOIDCOrigin(base.api, defaultKubernetesOIDCDiscoveryBaseURL)
	if service && !base.proxyPrefix {
		base.workload = defaultKubernetesOIDCDiscoveryBaseURL
	}
	return base, nil
}

func validOIDCPath(u *url.URL) bool {
	if u.Path == "" || u.Path == "/" {
		return true
	}
	return u.RawPath == "" && !strings.ContainsAny(u.Path, "%\\") && path.Clean(u.Path) == strings.TrimSuffix(u.Path, "/")
}

// A proxy can advertise a public key URL outside its API prefix or a URL that
// already includes the prefix. Classify that URL before trying the API fallback.
func (base oidcDiscoveryBase) keyRequestURL(advertised string) string {
	keys, err := url.Parse(advertised)
	if err != nil {
		return advertised
	}
	if base.workload != "" && base.api != base.workload && sameOIDCOrigin(base.workload, advertised) {
		return base.api + keys.RequestURI()
	}
	if base.proxyPrefix && validOIDCPath(keys) {
		return advertised
	}
	if sameOIDCOrigin(base.api, advertised) && isStandardKubernetesJWKSURL(advertised) {
		return base.api + keys.RequestURI()
	}
	return advertised
}

func issuerJWKSRediscoveryURL(ctx context.Context, client *http.Client, issuerURL string) (string, bool) {
	if issuerURL == "" {
		return "", false
	}

	issuer, err := url.Parse(issuerURL)
	if err != nil || issuer.Scheme == "" || issuer.Host == "" {
		return "", false
	}

	wellKnownURL := strings.TrimRight(issuerURL, "/") + oidcWellKnownConfigurationPath
	oidcConfig, err := fetchOIDCWellKnown(ctx, client, wellKnownURL, portauth.PublicIssuer)
	if err != nil || oidcConfig == nil || oidcConfig.Issuer != issuerURL || oidcConfig.JWKSURI == "" {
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
	return ""
}

func kubernetesJWKSFallbackURL(baseURL, jwksURL string) (string, bool) {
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
	// On the same origin, only a canonical path outside the API prefix can
	// have a distinct fallback. Never reinterpret an escaped path as an API URL.
	if sameOIDCOrigin(baseURL, jwksURL) && (!validOIDCPath(jwks) || matchesKubernetesAPI(base, jwks)) {
		return "", false
	}
	if !isStandardKubernetesJWKSURL(jwksURL) {
		return "", false
	}

	base.Path = strings.TrimRight(base.Path, "/") + jwks.Path
	base.RawQuery = jwks.RawQuery
	return base.String(), true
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
