package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

type oidcRoundTripFunc func(*http.Request) (*http.Response, error)

func (f oidcRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDiscoveryResponseReadFailure(t *testing.T) {
	const target = "https://api.example/private"
	for _, endpoint := range []portauth.DiscoveryEndpoint{portauth.KubernetesIssuer, portauth.ExternalJWKS} {
		t.Run(endpoint.String(), func(t *testing.T) {
			for _, tt := range []struct {
				name    string
				content string
				readErr error
			}{
				{"transport EOF", "", io.EOF},
				{"interrupted", "{", io.ErrUnexpectedEOF},
				{"timed out", "{", context.DeadlineExceeded},
				{"empty document", "", nil},
				{"incomplete document", "{", nil},
				{"malformed document", "private", nil},
			} {
				t.Run(tt.name, func(t *testing.T) {
					client := &http.Client{Transport: oidcRoundTripFunc(func(*http.Request) (*http.Response, error) {
						if errors.Is(tt.readErr, io.EOF) {
							return nil, tt.readErr
						}
						var body io.Reader = strings.NewReader(tt.content)
						if tt.readErr != nil {
							body = io.MultiReader(body, iotest.ErrReader(tt.readErr))
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
					})}
					var err error
					if endpoint == portauth.KubernetesIssuer {
						_, err = fetchOIDCWellKnown(t.Context(), client, target, endpoint)
					} else {
						_, err = fetchJWKSKeysWithClient(t.Context(), client, target, endpoint)
					}
					var failure *portauth.DiscoveryError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, endpoint, failure.Endpoint)
					require.Zero(t, failure.StatusCode)
					require.NotContains(t, err.Error(), "private")
					if tt.readErr != nil {
						require.ErrorIs(t, err, tt.readErr)
						require.NotErrorIs(t, err, portauth.ErrDiscoveryContentInvalid)
						return
					}
					require.ErrorIs(t, err, portauth.ErrDiscoveryContentInvalid)
					require.NotErrorIs(t, err, io.EOF)
					require.NotErrorIs(t, err, io.ErrUnexpectedEOF)
				})
			}
		})
	}
}

func TestDiscoverConfigReportsFailingRequest(t *testing.T) {
	const (
		custom   = "/private/keys?query=hidden"
		standard = kubernetesOIDCJWKSPath + "?query=hidden"
	)
	for _, tt := range []struct {
		name     string
		endpoint portauth.DiscoveryEndpoint
		code     int
	}{
		{"API issuer", portauth.KubernetesIssuer, http.StatusForbidden},
		{"API keys", portauth.KubernetesJWKS, http.StatusForbidden},
		{"publisher on another port", portauth.ExternalJWKS, http.StatusUnauthorized},
		{"publisher denial survives missing rediscovery document", portauth.ExternalJWKS, http.StatusForbidden},
		{"public keys on API origin after rediscovery", portauth.RediscoveredJWKS, http.StatusForbidden},
		{"API fallback after external failure", portauth.KubernetesJWKSFallback, http.StatusForbidden},
		{"invalid keys", portauth.ExternalJWKS, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deny := func(w http.ResponseWriter) {
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte("private response"))
			}
			publisher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				if tt.endpoint == portauth.ExternalJWKS {
					deny(w)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer publisher.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				base := "http://" + r.Host
				switch r.URL.Path {
				case oidcWellKnownConfigurationPath:
					assert.NotEmpty(t, r.Header.Get("Authorization"))
					if tt.endpoint == portauth.KubernetesIssuer {
						deny(w)
						return
					}
					doc := oidcWellKnownDocument{Issuer: base + "/issuer", JWKSURI: publisher.URL + custom}
					switch tt.endpoint {
					case portauth.KubernetesJWKS:
						doc.JWKSURI = base + custom
					case portauth.KubernetesJWKSFallback:
						doc.JWKSURI = publisher.URL + standard
					}
					assert.NoError(t, json.NewEncoder(w).Encode(doc))
				case "/issuer" + oidcWellKnownConfigurationPath:
					assert.Empty(t, r.Header.Get("Authorization"))
					if tt.endpoint != portauth.RediscoveredJWKS {
						http.NotFound(w, r)
						return
					}
					assert.NoError(t, json.NewEncoder(w).Encode(oidcWellKnownDocument{Issuer: base + "/issuer", JWKSURI: base + standard}))
				default:
					assert.Equal(t, "hidden", r.URL.Query().Get("query"))
					assert.Equal(t, tt.endpoint != portauth.RediscoveredJWKS, r.Header.Get("Authorization") != "")
					deny(w)
				}
			}))
			defer api.Close()
			result, err := DiscoverConfig(t.Context(), &rest.Config{Host: api.URL, BearerToken: "test-operator"}, api.URL)
			var failure *portauth.DiscoveryError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tt.endpoint, failure.Endpoint)
			require.Contains(t, err.Error(), tt.endpoint.String())
			for _, value := range []string{"private", "query", "hidden", "response", "test-operator", "127.0.0.1", "://", "/openid"} {
				require.NotContains(t, strings.ToLower(err.Error()), value)
			}
			code, ok := portauth.DiscoveryStatusCode(err)
			if tt.code == http.StatusOK {
				require.False(t, ok)
				require.ErrorIs(t, err, portauth.ErrDiscoveryContentInvalid)
			} else {
				require.True(t, ok)
				require.Equal(t, tt.code, code)
			}
			if tt.endpoint == portauth.KubernetesIssuer {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Empty(t, result.JWKSKeys)
				require.Empty(t, result.JWKSURL)
				require.Empty(t, result.OIDCDiscoveryURL)
			}
		})
	}
}

func TestJWKSFailureSelection(t *testing.T) {
	for _, route := range []struct{ name, publisher, path string }{
		{"external", "https://issuer.example", kubernetesOIDCJWKSPath},
		{"outside API prefix", "https://api.example", kubernetesOIDCJWKSPath},
		{"legacy outside API prefix", "https://api.example", legacyOIDCJWKSPath},
	} {
		t.Run(route.name, func(t *testing.T) {
			testJWKSFailureSelection(t, route.publisher, route.path+"?version=1")
		})
	}
}

func testJWKSFailureSelection(t *testing.T, publisher, standard string) {
	t.Helper()
	const (
		api       = "https://api.example/cluster/a"
		issuer    = "https://issuer.example"
		alternate = "https://alternate.example/keys"
		malformed = -1
	)
	keys, err := json.Marshal(jwksDocument{Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}}})
	require.NoError(t, err)
	for _, tt := range []struct {
		name                               string
		advertised, rediscovered, fallback int
		wantEndpoint                       portauth.DiscoveryEndpoint
		wantStatus                         int
	}{
		{"missing fallback", 403, 0, 404, portauth.ExternalJWKS, 403},
		{"malformed fallback", 401, 404, malformed, portauth.ExternalJWKS, 401},
		{"intermediate outage", 403, 503, 404, portauth.ExternalJWKS, 403},
		{"latest denial", 401, 403, 404, portauth.RediscoveredJWKS, 403},
		{"rediscovered denial", 404, 401, 404, portauth.RediscoveredJWKS, 401},
		{"fallback denial", 403, 401, 403, portauth.KubernetesJWKSFallback, 403},
		{"throttled fallback", 403, 0, 429, portauth.KubernetesJWKSFallback, 429},
		{"unavailable fallback", 403, 0, 503, portauth.KubernetesJWKSFallback, 503},
		{"interrupted fallback", 403, 0, 0, portauth.KubernetesJWKSFallback, 0},
		{"denied metadata only", 404, 0, 404, portauth.KubernetesJWKSFallback, 404},
		{"all keys missing", 404, 404, 404, portauth.KubernetesJWKSFallback, 404},
		{"rediscovered keys succeed", 403, 200, 0, 0, 0},
		{"fallback succeeds", 403, 401, 200, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc := &oidcWellKnownDocument{Issuer: issuer, JWKSURI: publisher + standard}
			var requests []string
			public := &http.Client{Transport: oidcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, "public "+req.URL.String())
				switch req.URL.String() {
				case doc.JWKSURI:
					return oidcTestResponse(tt.advertised, ""), nil
				case issuer + oidcWellKnownConfigurationPath:
					if tt.rediscovered == 0 {
						return oidcTestResponse(http.StatusForbidden, ""), nil
					}
					body, err := json.Marshal(oidcWellKnownDocument{Issuer: issuer, JWKSURI: alternate})
					require.NoError(t, err)
					return oidcTestResponse(http.StatusOK, string(body)), nil
				default:
					require.Equal(t, alternate, req.URL.String())
					return oidcTestResponse(tt.rediscovered, string(keys)), nil
				}
			})}
			cfg := &rest.Config{Host: api}
			cfg.Wrap(func(http.RoundTripper) http.RoundTripper {
				return oidcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests = append(requests, "API "+req.URL.String())
					switch tt.fallback {
					case 0:
						return nil, io.ErrUnexpectedEOF
					case malformed:
						return oidcTestResponse(http.StatusOK, "{"), nil
					default:
						return oidcTestResponse(tt.fallback, string(keys)), nil
					}
				})
			})

			base, err := discoveryBase(cfg, "")
			require.NoError(t, err)
			result, err := buildDiscoveredOIDCConfig(t.Context(), cfg, base, doc, public)
			want := []string{"public " + doc.JWKSURI, "public " + issuer + oidcWellKnownConfigurationPath}
			if tt.rediscovered != 0 {
				want = append(want, "public "+alternate)
			}
			if tt.rediscovered != http.StatusOK {
				want = append(want, "API "+api+standard)
			}
			require.Equal(t, want, requests)
			require.Equal(t, issuer, result.IssuerURL)
			if tt.wantEndpoint == 0 {
				require.NoError(t, err)
				require.Len(t, result.JWKSKeys, 1)
				return
			}
			require.Empty(t, result.JWKSKeys)
			var failure *portauth.DiscoveryError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tt.wantEndpoint, failure.Endpoint)
			require.Equal(t, tt.wantStatus, failure.StatusCode)
			if tt.wantStatus == 0 {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}
		})
	}
}
