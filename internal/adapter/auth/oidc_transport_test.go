package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func TestDiscoverConfigJWKSAuthentication(t *testing.T) {
	const token = "test-kubernetes-token"
	const jwksPath = kubernetesOIDCJWKSPath + "?key=current"
	jwks := jwksDocument{Keys: []jwkKey{{Kty: "RSA", X5c: []string{validJWKSX5C}}}}

	for _, tt := range []struct {
		name          string
		external      bool
		fallbackToAPI bool
	}{
		{name: "Kubernetes JWKS uses API authentication"},
		{name: "external JWKS uses no API authentication", external: true},
		{name: "unavailable external JWKS falls back to the API", external: true, fallbackToAPI: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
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
					if tt.fallbackToAPI {
						issuer = public.URL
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
			case tt.external:
				assert.Equal(t, public.URL+jwksPath, result.JWKSURL)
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
	keys, err := FetchJWKSKeys(t.Context(), cfg, api.URL+sameOriginPath)
	require.NoError(t, err)
	require.Len(t, keys, 1)

	_, err = FetchJWKSKeys(t.Context(), cfg, api.URL+crossOriginPath)
	require.ErrorContains(t, err, "must stay on the API server origin")

	_, err = DiscoverConfig(t.Context(), cfg, api.URL)
	require.ErrorContains(t, err, "must stay on the API server origin")
}

func TestSameOIDCOrigin(t *testing.T) {
	const base = "https://kubernetes.default.svc"
	for _, tt := range []struct {
		target string
		want   bool
	}{
		{target: "https://Kubernetes.default.svc:443/openid/v1/jwks", want: true},
		{target: "https://kubernetes.default.svc:6443/openid/v1/jwks"},
		{target: "http://kubernetes.default.svc:443/openid/v1/jwks"},
		{target: "https://kubernetes.default.svc.example/openid/v1/jwks"},
		{target: "https://user@kubernetes.default.svc/openid/v1/jwks"},
		{target: "/openid/v1/jwks"},
	} {
		t.Run(tt.target, func(t *testing.T) {
			assert.Equal(t, tt.want, sameOIDCOrigin(base, tt.target))
		})
	}
}
