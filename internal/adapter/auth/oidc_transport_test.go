package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/cert"

	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func TestDiscoverConfigJWKSAuthentication(t *testing.T) {
	const token = "test-kubernetes-token"
	const jwksPath = kubernetesOIDCJWKSPath + "?key=current"
	jwks := jwksDocument{Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}}}

	for _, tt := range []struct {
		name          string
		external      bool
		publicIssuer  bool
		apiIssuer     bool
		fallbackToAPI bool
	}{
		{name: "Kubernetes JWKS uses API authentication"},
		{name: "external JWKS uses no API authentication", external: true},
		{name: "external issuer keeps dynamic discovery", external: true, publicIssuer: true},
		{name: "API issuer keeps its standard key URL and query", external: true, apiIssuer: true},
		{name: "unavailable external JWKS falls back to the API", external: true, fallbackToAPI: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				if r.URL.Path == oidcWellKnownConfigurationPath {
					if !tt.publicIssuer {
						http.NotFound(w, r)
						return
					}
					issuer := "http://" + r.Host
					assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{Issuer: issuer, JWKSURI: issuer + jwksPath}))
					return
				}
				if tt.fallbackToAPI {
					http.NotFound(w, r)
					return
				}
				assert.Equal(t, jwksPath, r.URL.RequestURI())
				assert.NoError(t, json.NewEncoder(w).Encode(jwks))
			}))
			defer public.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
				switch r.URL.Path {
				case oidcWellKnownConfigurationPath:
					issuer := "https://issuer.example"
					jwksURL := "http://" + r.Host + jwksPath
					if tt.external {
						jwksURL = public.URL + jwksPath
					}
					if tt.fallbackToAPI || tt.publicIssuer {
						issuer = public.URL
					}
					if tt.apiIssuer {
						issuer = "http://" + r.Host
					}
					assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{Issuer: issuer, JWKSURI: jwksURL}))
				case kubernetesOIDCJWKSPath:
					assert.Equal(t, jwksPath, r.URL.RequestURI())
					assert.NoError(t, json.NewEncoder(w).Encode(jwks))
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			cfg := &rest.Config{Host: public.URL, BearerToken: token}
			result, err := DiscoverConfig(t.Context(), cfg, api.URL)
			require.NoError(t, err)
			assert.Equal(t, public.URL, cfg.Host, "discovery must not mutate the caller's config")
			require.Len(t, result.JWKSKeys, 1)
			switch {
			case tt.fallbackToAPI:
				assert.Equal(t, api.URL, result.OIDCDiscoveryURL)
				assert.Empty(t, result.JWKSURL)
			case tt.publicIssuer:
				assert.Equal(t, public.URL, result.OIDCDiscoveryURL)
				assert.Empty(t, result.OIDCDiscoveryCAPEM)
			case tt.external && !tt.apiIssuer:
				assert.Empty(t, result.OIDCDiscoveryURL)
				assert.Empty(t, result.JWKSURL)
				assert.Empty(t, result.JWKSCAPEM)
			default:
				assert.Equal(t, api.URL+jwksPath, result.JWKSURL)
			}
		})
	}
}

func TestKubernetesOIDCRedirects(t *testing.T) {
	const token = "test-kubernetes-token"
	const sameOriginPath = "/same-origin"
	const crossOriginPath = "/cross-origin"
	const keysPath = "/keys"

	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("authenticated Kubernetes OIDC client contacted another origin")
		http.NotFound(w, r)
	}))
	defer external.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case sameOriginPath:
			http.Redirect(w, r, keysPath, http.StatusFound)
		case crossOriginPath, oidcWellKnownConfigurationPath:
			http.Redirect(w, r, external.URL+keysPath, http.StatusFound)
		case keysPath:
			assert.NoError(t, json.NewEncoder(w).Encode(jwksDocument{
				Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}},
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	cfg := &rest.Config{Host: api.URL, BearerToken: token}
	keys, err := FetchJWKSKeys(t.Context(), cfg, api.URL, api.URL+sameOriginPath)
	require.NoError(t, err)
	require.Len(t, keys, 1)

	_, err = FetchJWKSKeys(t.Context(), cfg, api.URL, api.URL+crossOriginPath)
	require.ErrorContains(t, err, "must stay on the API server origin")

	_, err = DiscoverConfig(t.Context(), cfg, api.URL)
	require.ErrorContains(t, err, "must stay on the API server origin")
}

func TestDiscoverConfigAllowsSlowJWKSAndBoundsStalledRequests(t *testing.T) {
	jwks := jwksDocument{Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}}}
	for _, tt := range []struct {
		name            string
		slowIssuer      bool
		advertisedOnAPI bool
		slowSuccess     bool
	}{
		{name: "slow advertised endpoint can still succeed", slowSuccess: true},
		{name: "issuer rediscovery after stalled advertised endpoint"},
		{name: "issuer rediscovery after stalled API JWKS", advertisedOnAPI: true},
		{name: "API fallback after stalled advertised endpoint and issuer", slowIssuer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			advertised := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tt.slowSuccess {
					<-r.Context().Done()
					return
				}
				select {
				case <-time.After(900 * time.Millisecond):
					assert.NoError(t, json.NewEncoder(w).Encode(jwks))
				case <-r.Context().Done():
				}
			}))
			defer advertised.Close()

			issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case tt.slowSuccess:
					http.NotFound(w, r)
				case tt.slowIssuer:
					<-r.Context().Done()
				case r.URL.Path == oidcWellKnownConfigurationPath:
					base := "http://" + r.Host
					assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{Issuer: base, JWKSURI: base + "/keys"}))
				case r.URL.Path == "/keys":
					assert.NoError(t, json.NewEncoder(w).Encode(jwks))
				default:
					http.NotFound(w, r)
				}
			}))
			defer issuer.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case oidcWellKnownConfigurationPath:
					jwksBase := advertised.URL
					if tt.advertisedOnAPI {
						jwksBase = "http://" + r.Host
					}
					assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{
						Issuer:  issuer.URL,
						JWKSURI: jwksBase + kubernetesOIDCJWKSPath,
					}))
				case kubernetesOIDCJWKSPath:
					if tt.advertisedOnAPI {
						<-r.Context().Done()
						return
					}
					if tt.slowSuccess {
						http.NotFound(w, r)
						return
					}
					assert.NoError(t, json.NewEncoder(w).Encode(jwks))
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			cfg := &rest.Config{Host: api.URL}
			if !tt.slowSuccess {
				// Let each stalled request reach its own timeout before the overall deadline.
				original := http.DefaultTransport
				transport := original.(*http.Transport).Clone()
				transport.ResponseHeaderTimeout = 200 * time.Millisecond
				http.DefaultTransport = transport
				cfg.Transport = transport
				t.Cleanup(func() {
					http.DefaultTransport = original
					transport.CloseIdleConnections()
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			result, err := DiscoverConfig(ctx, cfg, api.URL)
			require.NoError(t, err)
			require.Len(t, result.JWKSKeys, 1)
			if tt.slowIssuer {
				assert.Equal(t, api.URL, result.OIDCDiscoveryURL)
			} else if !tt.slowSuccess {
				assert.Equal(t, issuer.URL, result.OIDCDiscoveryURL)
			} else {
				assert.Empty(t, result.OIDCDiscoveryURL)
				assert.Empty(t, result.JWKSURL)
			}
		})
	}
}

func TestDiscoverConfigExternalHTTPSKeys(t *testing.T) {
	const token = "test-kubernetes-token"
	public := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.NoError(t, json.NewEncoder(w).Encode(jwksDocument{
			Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}},
		}))
	}))
	defer public.Close()

	for _, tc := range []struct {
		name, path                     string
		issuerOnKeyHost, trustExternal bool
		wantDiscovery, wantJWKS        bool
	}{
		{name: "API trust alone is insufficient", path: "/keys", issuerOnKeyHost: true},
		{name: "issuer discovery", path: "/keys", issuerOnKeyHost: true, trustExternal: true, wantDiscovery: true},
		{name: "separate key host", path: "/keys?current=true", trustExternal: true, wantJWKS: true},
		{name: "standard path retains static bootstrap", path: kubernetesOIDCJWKSPath, trustExternal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both TLS fixtures use the same test certificate. Only the API client
			// trusts it until it is also installed in the public transport's roots.
			original := http.DefaultTransport
			transport := original.(*http.Transport).Clone()
			roots := x509.NewCertPool()
			if tc.trustExternal {
				roots.AddCert(public.Certificate())
			}
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
			http.DefaultTransport = transport
			t.Cleanup(func() {
				http.DefaultTransport = original
				transport.CloseIdleConnections()
			})

			issuer := "https://issuer.example"
			if tc.issuerOnKeyHost {
				issuer = public.URL
			}
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
				assert.Equal(t, oidcWellKnownConfigurationPath, r.URL.Path)
				assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{
					Issuer: issuer, JWKSURI: public.URL + tc.path,
				}))
			}))
			defer api.Close()
			cfg := &rest.Config{Host: api.URL, BearerToken: token}
			cfg.CAData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
			got, err := DiscoverConfig(t.Context(), cfg, api.URL)
			if !tc.trustExternal {
				require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
				require.NotNil(t, got)
				require.Empty(t, got.JWKSKeys)
				require.Empty(t, got.JWKSURL)
				require.Empty(t, got.OIDCDiscoveryURL)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.JWKSKeys, 1)
			require.Empty(t, got.JWKSCAPEM)
			require.Empty(t, got.OIDCDiscoveryCAPEM)
			require.Equal(t, tc.wantJWKS, got.UsePublicJWKS)
			if tc.wantDiscovery {
				require.Equal(t, issuer, got.OIDCDiscoveryURL)
			} else {
				require.Empty(t, got.OIDCDiscoveryURL)
			}
			if tc.wantJWKS {
				require.Equal(t, public.URL+tc.path, got.JWKSURL)
			} else {
				require.Empty(t, got.JWKSURL)
			}
		})
	}
}

func TestDiscoverConfigPreservesIssuerRediscovery(t *testing.T) {
	const alternatePath = "/issuer-keys"
	const customPath = "/custom"
	// httptest normally gives every TLS server the same certificate. Use a
	// separate API root to exercise the 0.7 issuer rediscovery path.
	apiPEM, keyPEM, err := cert.GenerateSelfSignedCertKey("127.0.0.1", nil, nil)
	require.NoError(t, err)
	apiCert, err := tls.X509KeyPair(apiPEM, keyPEM)
	require.NoError(t, err)
	serveKeys := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.NoError(t, json.NewEncoder(w).Encode(jwksDocument{
			Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}},
		}))
	})
	mirror := httptest.NewUnstartedServer(serveKeys)
	mirror.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{apiCert}}
	mirror.StartTLS()
	defer mirror.Close()
	keyServer := httptest.NewTLSServer(serveKeys)
	defer keyServer.Close()
	for _, tt := range []struct {
		name, advertised, discovered                 string
		sharedCA, mismatch, redirect, split, dynamic bool
		wantErr, directKeys                          bool
	}{
		{name: "issuer serves advertised keys", advertised: kubernetesOIDCJWKSPath, discovered: kubernetesOIDCJWKSPath, dynamic: true},
		{name: "public endpoint redirects to a shared root", advertised: kubernetesOIDCJWKSPath, discovered: kubernetesOIDCJWKSPath, redirect: true, dynamic: true},
		{name: "legacy path with different issuer keys URL", advertised: legacyOIDCJWKSPath, discovered: alternatePath, dynamic: true},
		{name: "custom path with verified metadata", advertised: customPath, discovered: customPath, dynamic: true},
		{name: "custom path without metadata", advertised: customPath, wantErr: true},
		{name: "custom path with mismatched issuer", advertised: customPath, discovered: customPath, mismatch: true, wantErr: true},
		{name: "custom path with unavailable replacement keys", advertised: customPath, discovered: "/missing", wantErr: true},
		{name: "separate key host with custom path", advertised: customPath, discovered: alternatePath, split: true, dynamic: true},
		{name: "separate key host without metadata", advertised: customPath, split: true, directKeys: true},
		{name: "missing issuer metadata", advertised: kubernetesOIDCJWKSPath},
		{name: "issuer mismatch", advertised: kubernetesOIDCJWKSPath, discovered: alternatePath, mismatch: true},
		{name: "issuer keys unavailable", advertised: kubernetesOIDCJWKSPath, discovered: "/missing"},
		{name: "shared trust keeps static keys", advertised: kubernetesOIDCJWKSPath, discovered: alternatePath, sharedCA: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			public := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				switch r.URL.Path {
				case oidcWellKnownConfigurationPath:
					if tt.discovered == "" {
						http.NotFound(w, r)
						return
					}
					issuer := "https://" + r.Host
					doc := oidcWellKnownDocument{Issuer: issuer, JWKSURI: issuer + tt.discovered}
					if tt.mismatch {
						doc.Issuer += "/other"
					}
					assert.NoError(t, json.NewEncoder(w).Encode(doc))
				case tt.advertised, alternatePath:
					if tt.redirect {
						http.Redirect(w, r, mirror.URL+alternatePath, http.StatusFound)
						return
					}
					serveKeys(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			defer public.Close()
			original := http.DefaultTransport
			transport := original.(*http.Transport).Clone()
			roots := x509.NewCertPool()
			roots.AddCert(public.Certificate())
			roots.AddCert(mirror.Certificate())
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
			http.DefaultTransport = transport
			t.Cleanup(func() {
				http.DefaultTransport = original
				transport.CloseIdleConnections()
			})

			advertised := public.URL + tt.advertised
			if tt.split {
				advertised = keyServer.URL + tt.advertised
			}
			api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer api-only", r.Header.Get("Authorization"))
				assert.Equal(t, oidcWellKnownConfigurationPath, r.URL.Path)
				assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{
					Issuer: public.URL, JWKSURI: advertised,
				}))
			}))
			api.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{apiCert}}
			api.StartTLS()
			defer api.Close()
			cfg := &rest.Config{Host: api.URL, BearerToken: "api-only"}
			cfg.CAData = append([]byte(nil), apiPEM...)
			if tt.sharedCA {
				cfg.CAData = append(cfg.CAData, pem.EncodeToMemory(&pem.Block{
					Type: "CERTIFICATE", Bytes: public.Certificate().Raw,
				})...)
			}
			got, err := DiscoverConfig(t.Context(), cfg, api.URL)
			if tt.wantErr {
				require.Error(t, err)
				require.NotNil(t, got)
				require.Equal(t, public.URL, got.IssuerURL)
				require.Empty(t, got.JWKSKeys)
				require.Empty(t, got.OIDCDiscoveryURL)
				require.Empty(t, got.JWKSURL)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.JWKSKeys, 1)
			require.Equal(t, tt.directKeys, got.UsePublicJWKS)
			if tt.directKeys {
				require.Equal(t, advertised, got.JWKSURL)
			} else {
				require.Empty(t, got.JWKSURL)
			}
			require.Empty(t, got.JWKSCAPEM)
			require.Empty(t, got.OIDCDiscoveryCAPEM)
			if tt.dynamic {
				require.Equal(t, public.URL, got.OIDCDiscoveryURL)
			} else {
				require.Empty(t, got.OIDCDiscoveryURL)
			}
		})
	}
}

func TestDiscoverConfigPreservesDirectJWKSWithExplicitDefaultPort(t *testing.T) {
	const implicit = "https://127.0.0.1"
	const explicit = implicit + ":443"
	const path = "/custom/keys?current=true"
	public := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		if r.URL.RequestURI() != path {
			http.NotFound(w, r)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(jwksDocument{
			Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}},
		}))
	}))
	defer public.Close()

	// Route both forms of the public URL to the test server without binding port 443.
	original := http.DefaultTransport
	transport := public.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		assert.Equal(t, "127.0.0.1:443", addr)
		return (&net.Dialer{}).DialContext(ctx, network, public.Listener.Addr().String())
	}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = original
		transport.CloseIdleConnections()
	})

	sharedCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: public.Certificate().Raw})
	apiCA, _, err := cert.GenerateSelfSignedCertKey("kubernetes.default.svc", nil, nil)
	require.NoError(t, err)
	for _, tt := range []struct {
		name, issuer, keys string
		ca                 []byte
	}{
		{"explicit JWKS port", implicit, explicit, sharedCA},
		{"explicit issuer port", explicit, implicit, sharedCA},
		{"issuer rediscovery unavailable", implicit, explicit, apiCA},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &rest.Config{Host: defaultKubernetesOIDCDiscoveryBaseURL, BearerToken: "api-only"}
			cfg.CAData = tt.ca
			doc := &oidcWellKnownDocument{Issuer: tt.issuer, JWKSURI: tt.keys + path}
			require.True(t, sameOIDCOrigin(doc.Issuer, doc.JWKSURI))
			got, err := buildDiscoveredOIDCConfig(t.Context(), cfg, cfg.Host, doc)
			require.NoError(t, err)
			require.Equal(t, doc.Issuer, got.IssuerURL)
			require.Equal(t, doc.JWKSURI, got.JWKSURL)
			require.True(t, got.UsePublicJWKS)
			require.Len(t, got.JWKSKeys, 1)
			require.Empty(t, got.OIDCDiscoveryURL)
			require.Empty(t, got.OIDCDiscoveryCAPEM)
			require.Empty(t, got.JWKSCAPEM)
		})
	}
}

func TestSelectOIDCKeySourceWithSystemTrust(t *testing.T) {
	const implicit = "https://kubernetes.default.svc"
	const explicit = implicit + ":443"
	const path = kubernetesOIDCJWKSPath + "?selector=one"
	for _, tt := range []struct {
		name, api, issuer, keys, wantURL string
	}{
		{"API omits port", implicit, implicit, explicit + path, implicit + path},
		{"API specifies port", explicit, explicit, implicit + path, explicit + path},
		{"external issuer keeps static keys", implicit, "https://issuer.example", "https://issuer.example:443/custom", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := &portauth.OIDCConfig{IssuerURL: tt.issuer}
			selectOIDCKeySource(got, nil, tt.api, tt.keys)
			require.Empty(t, got.OIDCDiscoveryURL)
			require.Equal(t, tt.wantURL, got.JWKSURL)
			require.False(t, got.UsePublicJWKS)
		})
	}
}

func TestIssuerRediscoveryRequiresMatchingIssuer(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{
			Issuer: "https://another.example", JWKSURI: "https://another.example/keys",
		}))
	}))
	defer issuer.Close()
	_, ok := issuerJWKSRediscoveryURL(t.Context(), issuer.URL)
	require.False(t, ok)
}

func TestPublicOIDCRedirectPreservesHTTPS(t *testing.T) {
	initial := httptest.NewRequest(http.MethodGet, "https://issuer.example/keys", nil)
	plain := httptest.NewRequest(http.MethodGet, "http://issuer.example/keys", nil)
	require.Error(t, checkPublicOIDCRedirect(plain, []*http.Request{plain, initial}))
	for _, tt := range []struct {
		target    string
		wantError bool
	}{
		{target: "https://keys.example/keys"},
		{target: "http://keys.example/keys", wantError: true},
		{target: "https://user@keys.example/keys", wantError: true},
	} {
		t.Run(tt.target, func(t *testing.T) {
			err := checkPublicOIDCRedirect(httptest.NewRequest(http.MethodGet, tt.target, nil), []*http.Request{initial})
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDiscoverConfigPreservesExecPluginClusterServer(t *testing.T) {
	const kubeconfigServer = "https://configured-api.example"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{Issuer: "https://issuer.example"}))
	}))
	defer api.Close()

	var execServer string
	cfg := &rest.Config{
		Host:        kubeconfigServer,
		BearerToken: "test-kubernetes-token",
		ExecProvider: &clientcmdapi.ExecConfig{
			Command:            "unused-test-exec-plugin",
			APIVersion:         "client.authentication.k8s.io/v1",
			InteractiveMode:    clientcmdapi.NeverExecInteractiveMode,
			ProvideClusterInfo: true,
		},
		Proxy: func(r *http.Request) (*url.URL, error) {
			// Client-go resolves the proxy for the cluster metadata before authentication.
			if r.URL.Path == "" {
				execServer = r.URL.String()
			}
			return nil, nil
		},
	}
	// The static bearer token keeps client-go from executing the test plugin.
	_, err := DiscoverConfig(t.Context(), cfg, api.URL)
	require.NoError(t, err)
	assert.Equal(t, kubeconfigServer, execServer)
}

func TestSameOIDCOrigin(t *testing.T) {
	const base = "https://kubernetes.default.svc"
	for _, tt := range []struct {
		target                   string
		wantOrigin, wantSameHost bool
	}{
		{target: "https://Kubernetes.default.svc/openid/v1/jwks", wantOrigin: true, wantSameHost: true},
		{target: "https://Kubernetes.default.svc:443/openid/v1/jwks", wantOrigin: true},
		{target: "https://kubernetes.default.svc:6443/openid/v1/jwks"},
		{target: "http://kubernetes.default.svc:443/openid/v1/jwks"},
		{target: "https://kubernetes.default.svc.example/openid/v1/jwks"},
		{target: "https://user@kubernetes.default.svc/openid/v1/jwks"},
		{target: "/openid/v1/jwks"},
	} {
		t.Run(tt.target, func(t *testing.T) {
			assert.Equal(t, tt.wantOrigin, sameOIDCOrigin(base, tt.target))
			assert.Equal(t, tt.wantSameHost, sameOIDCSchemeAndHost(base, tt.target))
		})
	}
}
