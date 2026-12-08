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

func newKubernetesOIDCClient(cfg *rest.Config) (*http.Client, error) {
	origin := parseOIDCOrigin(cfg.Host)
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
	// Check every request, including redirects, before client-go can add credentials.
	if oidcOrigin(req.URL) != t.origin {
		return nil, fmt.Errorf("authenticated Kubernetes OIDC requests must stay on the API server origin")
	}
	return t.next.RoundTrip(req)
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
	case "https":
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
