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
