package raftops

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	testUpgradeJWTLoginPath = "/v1/auth/jwt-operator/login"
	testUpgradeStepDownPath = "/v1/sys/step-down"
	testHealthPath          = "/v1/sys/health"
)

func TestLocalStepDownAuthenticatesBeforeRecheck(t *testing.T) {
	t.Parallel()
	for _, strategy := range []string{"", portopenbao.JWTAuthStrategyStandard} {
		t.Run("strategy="+strategy, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case testUpgradeJWTLoginPath:
					assert.Equal(t, int32(1), requests.Add(1))
					assert.Equal(t, http.MethodPost, r.Method)
					_, _ = fmt.Fprint(w, `{"auth":{"client_token":"local-token"}}`)
				case testHealthPath:
					assert.Equal(t, int32(2), requests.Add(1))
					assert.Empty(t, r.Header.Get("X-Vault-Token"))
					_, _ = fmt.Fprint(w, `{"initialized":true,"sealed":false,"standby":false}`)
				case testUpgradeStepDownPath:
					assert.Equal(t, int32(3), requests.Add(1))
					assert.Equal(t, http.MethodPut, r.Method)
					assert.Equal(t, "true", r.Header.Get("X-Vault-No-Request-Forwarding"))
					assert.Equal(t, "local-token", r.Header.Get("X-Vault-Token"))
					assert.Empty(t, r.Header.Get("X-Vault-Inline-Auth-Path"))
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			cfg := &ExecutorConfig{ClusterNamespace: "ns", ClusterName: "vault", JWTAuthStrategy: strategy}
			factory, closeClients := cfg.executorClients()
			defer closeClients()
			client, err := factory.NewWithJWT(t.Context(), server.URL, "role", "jwt")
			require.NoError(t, err)
			request, err := client.PrepareLocalStepDown(t.Context())
			require.NoError(t, err)
			probe := func(ctx context.Context, url string) (bool, error) {
				reader, err := factory.New(url)
				require.NoError(t, err)
				return reader.IsLeader(ctx)
			}
			require.NoError(t, stepDownIfLeader(t.Context(), logr.Discard(), server.URL, probe, request))
			require.Equal(t, int32(3), requests.Load())
		})
	}
}

func TestExecutorRejectsRedirectedLeadershipAndLogin(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("followed a redirect to another Pod")
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	cfg := &ExecutorConfig{ClusterNamespace: "ns", ClusterName: "vault", JWTAuthStrategy: portopenbao.JWTAuthStrategyStandard}
	factory, closeClients := cfg.executorClients()
	defer closeClients()
	client, err := factory.New(server.URL)
	require.NoError(t, err)
	leader, err := client.IsLeader(t.Context())
	require.Error(t, err)
	require.False(t, leader)
	_, err = factory.NewWithJWT(t.Context(), server.URL, "role", "jwt")
	require.Error(t, err)
}
