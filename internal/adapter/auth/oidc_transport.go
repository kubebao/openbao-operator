package auth

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/client-go/rest"

	"github.com/kubebao/openbao-operator/internal/platform/kubernetestls"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

const oidcHTTPSScheme = "https"

func newKubernetesOIDCClient(cfg *rest.Config, apiServerURL string) (*http.Client, error) {
	api, err := url.Parse(apiServerURL)
	if err != nil || oidcOrigin(api) == "" || !validOIDCPath(api) {
		return nil, fmt.Errorf("invalid Kubernetes OIDC base URL: expected an HTTP or HTTPS origin without user information")
	}
	transport, err := rest.TransportFor(kubernetestls.WithPolicy(cfg))
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes OIDC transport: %w", err)
	}
	return &http.Client{
		Transport: kubernetesOIDCTransport{api: api, next: transport},
		Timeout:   defaultOIDCHTTPTimeout,
	}, nil
}

type kubernetesOIDCTransport struct {
	api  *url.URL
	next http.RoundTripper
}

func (t kubernetesOIDCTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Check every request, including redirects, before client-go can add credentials.
	if !matchesKubernetesAPI(t.api, req.URL) {
		return nil, portauth.ErrDiscoveryOrigin
	}
	return t.next.RoundTrip(req)
}

func matchesKubernetesAPI(api, target *url.URL) bool {
	origin := oidcOrigin(api)
	if origin == "" || origin != oidcOrigin(target) {
		return false
	}
	prefix := strings.TrimSuffix(api.Path, "/")
	return prefix == "" || validOIDCPath(target) && (target.Path == prefix || strings.HasPrefix(target.Path, prefix+"/"))
}

func isKubernetesOIDCEndpoint(apiURL, targetURL string) bool {
	api, err := url.Parse(apiURL)
	if err != nil {
		return false
	}
	target, err := url.Parse(targetURL)
	return err == nil && matchesKubernetesAPI(api, target)
}

// Keep HTTPS validation in effect for all hops of a public OIDC request.
func checkPublicOIDCRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 OIDC redirects")
	}
	if via[0].URL.Scheme == oidcHTTPSScheme && req.URL.Scheme != oidcHTTPSScheme {
		return fmt.Errorf("HTTPS OIDC requests must not redirect to non-HTTPS URLs")
	}
	return nil
}

func sameOIDCOrigin(baseURL, targetURL string) bool {
	base := parseOIDCOrigin(baseURL)
	return base != "" && base == parseOIDCOrigin(targetURL)
}

func parseOIDCOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return oidcOrigin(u)
}

func oidcOrigin(u *url.URL) string {
	host := u.Hostname()
	if host == "" || u.User != nil {
		return ""
	}
	// DNS names are case-insensitive, but IPv6 zone identifiers can be case-sensitive.
	if !strings.Contains(host, ":") {
		host = strings.ToLower(host)
	}

	port := u.Port()
	switch u.Scheme {
	case oidcHTTPSScheme:
		if port == "" {
			port = "443"
		}
	case "http":
		if port == "" {
			port = "80"
		}
	default:
		return ""
	}
	return u.Scheme + "://" + net.JoinHostPort(host, port)
}
