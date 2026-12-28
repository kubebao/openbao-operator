package auth

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/config"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func TestDiscoverySelectedAPI(t *testing.T) {
	const (
		service = defaultKubernetesOIDCDiscoveryBaseURL
		ip      = "https://192.0.2.1:443"
		origin  = "https://api.example"
		proxy   = origin + "/cluster/a"
		issuer  = "https://issuer.example"
		keys    = kubernetesOIDCJWKSPath + "?version=1"
		legacy  = legacyOIDCJWKSPath + "?version=2"
		custom  = "/custom/keys"
	)
	t.Setenv("KUBERNETES_SERVICE_HOST", "192.0.2.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	ca := "-----BEGIN CERTIFICATE-----\n" + validJWKSX5C + "\n-----END CERTIFICATE-----\n"
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, []byte(ca), 0o600))
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(ca)))
	keySet, err := json.Marshal(jwksDocument{Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}}})
	require.NoError(t, err)
	publicKey := jwkKey{Kty: "EC", Crv: "P-256", X: validECX, Y: validECY}
	publicSet, err := json.Marshal(jwksDocument{Keys: []jwkKey{publicKey}})
	require.NoError(t, err)
	publicPEM, err := pemPublicKeyFromJWK(publicKey)
	require.NoError(t, err)

	for _, tt := range []struct {
		name, server, advertised   string
		explicitBase               string
		noCA, fallback, rediscover bool
		wantAPI, wantPublic        []string
		discovery, jwks            string
	}{
		{name: "service IP", server: ip, advertised: ip + keys,
			wantAPI: []string{ip + keys}, discovery: service},
		{name: "service alias", server: ip, advertised: service + keys,
			wantAPI: []string{ip + keys}, discovery: service},
		{name: "service alias without CA", server: ip, advertised: service + keys, noCA: true,
			wantAPI: []string{ip + keys}, jwks: service + keys},
		{name: "custom service alias", server: ip, advertised: service + custom,
			wantAPI: []string{ip + custom}, jwks: service + custom},
		{name: "service DNS", server: service, advertised: service + legacyOIDCJWKSPath,
			wantAPI: []string{service + legacyOIDCJWKSPath}, discovery: service},
		{name: "public keys outside proxy prefix", server: proxy + "/", advertised: origin + keys,
			wantPublic: []string{origin + keys}},
		{name: "public legacy keys outside proxy prefix", server: proxy, advertised: origin + ":443" + legacy,
			noCA: true, wantPublic: []string{origin + ":443" + legacy}},
		{name: "proxy serves keys after public failure", server: proxy + "/", advertised: origin + keys, fallback: true,
			wantPublic: []string{origin + keys, issuer + oidcWellKnownConfigurationPath}, wantAPI: []string{proxy + keys}},
		{name: "proxy serves legacy keys after public failure", server: proxy, advertised: origin + legacy,
			noCA: true, fallback: true, wantPublic: []string{origin + legacy, issuer + oidcWellKnownConfigurationPath},
			wantAPI: []string{proxy + legacy}},
		{name: "standard path within API prefix", server: origin + "/openid", advertised: origin + keys,
			wantAPI: []string{origin + keys}},
		{name: "legacy path within API prefix", server: origin + "/.well-known/", advertised: origin + legacy,
			wantAPI: []string{origin + legacy}},
		{name: "explicit proxy base", server: ip, explicitBase: proxy + "/", advertised: origin + keys,
			wantAPI: []string{proxy + keys}, jwks: origin + keys},
		{name: "sibling proxy path", server: proxy, advertised: proxy + "b" + keys,
			wantPublic: []string{proxy + "b" + keys}},
		{name: "custom proxy keys", server: proxy, advertised: proxy + custom,
			wantAPI: []string{proxy + custom}},
		{name: "public publisher", server: proxy, advertised: issuer + custom,
			wantPublic: []string{issuer + custom}},
		{name: "public path outside proxy prefix", server: proxy, advertised: "https://api.example" + custom,
			wantPublic: []string{"https://api.example" + custom}},
		{name: "same API without configured CA", server: proxy, advertised: proxy + keys, noCA: true,
			wantAPI: []string{proxy + keys}},
		{name: "other kubeconfig in Pod", server: proxy, advertised: service + custom,
			wantPublic: []string{service + custom}},
		{name: "same IP with proxy path", server: ip + "/proxy", advertised: service + custom,
			wantPublic: []string{service + custom}},
		{name: "same IP with another port", server: "https://192.0.2.1:6443", advertised: service + custom,
			wantPublic: []string{service + custom}},
		{name: "service fallback", server: ip, advertised: issuer + keys, fallback: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{ip + keys}, discovery: service},
		{name: "public rediscovery stays public", server: proxy, advertised: issuer + keys, rediscover: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath, proxy + custom}},
		{name: "proxy fallback", server: proxy, advertised: issuer + keys, fallback: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath}, wantAPI: []string{proxy + keys}},
		{name: "proxy fallback without CA", server: proxy, advertised: issuer + keys, fallback: true, noCA: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{proxy + keys}},
		{name: "service IP fallback without CA", server: ip, advertised: issuer + keys, fallback: true, noCA: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{ip + keys}},
		{name: "service DNS fallback without CA", server: service, advertised: issuer + keys, fallback: true, noCA: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{service + keys}},
		{name: "legacy fallback without CA", server: proxy, advertised: issuer + legacyOIDCJWKSPath, fallback: true, noCA: true,
			wantPublic: []string{issuer + legacyOIDCJWKSPath, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{proxy + legacyOIDCJWKSPath}},
		{name: "explicit service fallback without CA", server: proxy, explicitBase: service + "/",
			advertised: issuer + keys, fallback: true, noCA: true,
			wantPublic: []string{issuer + keys, issuer + oidcWellKnownConfigurationPath},
			wantAPI:    []string{service + keys}, discovery: service},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var apiRequests, publicRequests []string
			cfg := &rest.Config{Host: tt.server}
			if !tt.noCA {
				if cfg.Host == ip {
					cfg.CAFile = caFile
				} else {
					cfg.CAData = []byte(ca)
				}
			}
			cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
				policy, err := utilnet.TLSClientConfig(next)
				require.NoError(t, err)
				require.NotNil(t, policy)
				require.GreaterOrEqual(t, policy.MinVersion, uint16(tls.VersionTLS12))
				require.False(t, policy.InsecureSkipVerify)
				if !tt.noCA {
					require.True(t, roots.Equal(policy.RootCAs))
				}
				return oidcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					apiRequests = append(apiRequests, req.URL.String())
					return oidcTestResponse(http.StatusOK, string(keySet)), nil
				})
			})
			public := &http.Client{Transport: oidcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				require.Empty(t, req.Header.Get("Authorization"))
				publicRequests = append(publicRequests, req.URL.String())
				if tt.rediscover && req.URL.Path == oidcWellKnownConfigurationPath {
					doc, err := json.Marshal(oidcWellKnownDocument{Issuer: issuer, JWKSURI: proxy + custom})
					require.NoError(t, err)
					return oidcTestResponse(http.StatusOK, string(doc)), nil
				}
				if tt.fallback || tt.rediscover && req.URL.String() == tt.advertised {
					return oidcTestResponse(http.StatusNotFound, ""), nil
				}
				return oidcTestResponse(http.StatusOK, string(publicSet)), nil
			})}
			base, err := discoveryBase(cfg, tt.explicitBase)
			require.NoError(t, err)
			doc := &oidcWellKnownDocument{Issuer: issuer, JWKSURI: tt.advertised}
			result, err := buildDiscoveredOIDCConfig(t.Context(), cfg, base, doc, public)
			require.NoError(t, err)
			require.Equal(t, tt.wantAPI, apiRequests)
			require.Equal(t, tt.wantPublic, publicRequests)
			require.Equal(t, issuer, result.IssuerURL)
			require.Len(t, result.JWKSKeys, 1)
			require.Equal(t, len(tt.wantAPI) == 0, result.JWKSKeys[0] == publicPEM)
			if len(tt.wantPublic) > 0 {
				checkFallbackBootstrap(t, result, tt.explicitBase != "" && tt.noCA)
			}
			require.Equal(t, tt.discovery, result.OIDCDiscoveryURL)
			require.Equal(t, tt.jwks, result.JWKSURL)
			if tt.discovery != "" && !tt.noCA {
				require.Equal(t, ca, result.OIDCDiscoveryCAPEM)
			} else {
				require.Empty(t, result.OIDCDiscoveryCAPEM)
			}
			if tt.jwks != "" && !tt.noCA {
				require.Equal(t, ca, result.JWKSCAPEM)
			} else {
				require.Empty(t, result.JWKSCAPEM)
			}
		})
	}
}

func checkFallbackBootstrap(t *testing.T, result *portauth.OIDCConfig, wantDiscovery bool) {
	t.Helper()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant"},
		Spec:       openbaov1alpha1.OpenBaoClusterSpec{Version: "2.6.5", Replicas: 1},
	}
	rendered, err := config.RenderSelfInitHCL(cluster, &config.OperatorBootstrapConfig{
		OIDCIssuerURL: result.IssuerURL, OIDCDiscoveryURL: result.OIDCDiscoveryURL,
		OIDCDiscoveryCAPEM: result.OIDCDiscoveryCAPEM, OIDCJWKSURL: result.JWKSURL,
		OIDCJWKSCAPEM: result.JWKSCAPEM, JWTKeysPEM: result.JWKSKeys,
		OperatorNS: "operator", OperatorSA: "controller",
	})
	require.NoError(t, err)
	hcl := string(rendered)
	require.True(t, strings.Contains(hcl, strconv.Quote(result.IssuerURL)))
	require.False(t, strings.Contains(hcl, "jwks_url"))
	require.Equal(t, wantDiscovery, strings.Contains(hcl, "oidc_discovery_url"))
	require.Equal(t, !wantDiscovery, strings.Contains(hcl, "jwt_validation_pubkeys"))
	require.Equal(t, !wantDiscovery, strings.Contains(hcl, strconv.Quote(result.JWKSKeys[0])))
}

func oidcTestResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func TestDiscoveryAPIRequiresHTTPS(t *testing.T) {
	for _, server := range []string{
		"", "http://api.example", "https://user@api.example", "https://api.example/?query=hidden",
		"https://api.example/#fragment", "https://api.example/cluster/../other", "https://api.example/a%2Fb",
	} {
		t.Run(server, func(t *testing.T) {
			cfg := &rest.Config{Host: server}
			cfg.Wrap(func(http.RoundTripper) http.RoundTripper {
				t.Fatal("invalid configuration reached the API transport")
				return nil
			})
			result, err := DiscoverConfig(t.Context(), cfg, "")
			require.Nil(t, result)
			require.ErrorIs(t, err, portauth.ErrDiscoveryServerInvalid)
			require.ErrorContains(t, err, portauth.KubernetesIssuer.String())
			require.NotContains(t, err.Error(), "api.example")
		})
	}
}

func TestDiscoveryAPIRedirectPrefix(t *testing.T) {
	const server = "https://api.example/cluster/a"
	for _, tt := range []struct {
		location string
		allowed  bool
	}{
		{"/cluster/a/issuer", true},
		{"/cluster/ab/issuer", false},
		{"/cluster/a/%2e%2e/b/issuer", false},
		{"https://other.example/cluster/a/issuer", false},
		{"http://api.example/cluster/a/issuer", false},
	} {
		t.Run(tt.location, func(t *testing.T) {
			cfg := &rest.Config{Host: server}
			var requests []string
			cfg.Wrap(func(http.RoundTripper) http.RoundTripper {
				return oidcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests = append(requests, req.URL.String())
					if len(requests) == 1 {
						resp := oidcTestResponse(http.StatusFound, "")
						resp.Header = http.Header{"Location": {tt.location}}
						return resp, nil
					}
					return oidcTestResponse(http.StatusOK, `{"issuer":"https://issuer.example"}`), nil
				})
			})
			_, err := DiscoverConfig(t.Context(), cfg, "")
			want := []string{server + oidcWellKnownConfigurationPath}
			if tt.allowed {
				require.NoError(t, err)
				want = append(want, server+"/issuer")
			} else {
				require.ErrorIs(t, err, portauth.ErrDiscoveryOrigin)
			}
			require.Equal(t, want, requests)
		})
	}
}
