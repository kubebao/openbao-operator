package auth

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/client-go/rest"

	"github.com/kubebao/openbao-operator/internal/platform/kubernetestls"
)

const oidcHTTPSScheme = "https"

func newKubernetesOIDCClient(cfg *rest.Config, apiServerURL string) (*http.Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("missing REST config for Kubernetes OIDC discovery")
	}
	origin := parseOIDCOrigin(apiServerURL)
	if origin == "" {
		return nil, fmt.Errorf("invalid Kubernetes OIDC base URL: expected an HTTP or HTTPS origin without user information")
	}
	transport, err := rest.TransportFor(kubernetestls.WithPolicy(cfg))
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes OIDC transport: %w", err)
	}
	return &http.Client{
		Transport: kubernetesOIDCTransport{origin: origin, next: transport},
		Timeout:   defaultOIDCHTTPTimeout,
	}, nil
}

type kubernetesOIDCTransport struct {
	origin string
	next   http.RoundTripper
}

func (t kubernetesOIDCTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Check each request before client-go adds credentials, including redirects.
	if oidcOrigin(req.URL) != t.origin {
		return nil, fmt.Errorf("authenticated Kubernetes OIDC requests must stay on the API server origin")
	}
	return t.next.RoundTrip(req)
}

// Keep HTTPS validation in effect for all hops of a public OIDC request.
func checkPublicOIDCRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 OIDC redirects")
	}
	if oidcOrigin(req.URL) == "" {
		return fmt.Errorf("invalid public OIDC redirect origin")
	}
	if len(via) > 0 && via[len(via)-1].URL.Scheme == oidcHTTPSScheme && req.URL.Scheme != oidcHTTPSScheme {
		return fmt.Errorf("HTTPS OIDC requests must not redirect to non-HTTPS URLs")
	}
	return nil
}

func sameOIDCOrigin(baseURL, targetURL string) bool {
	base := parseOIDCOrigin(baseURL)
	return base != "" && base == parseOIDCOrigin(targetURL)
}

func isHTTPSOIDCURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.Scheme == oidcHTTPSScheme && oidcOrigin(u) != ""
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
