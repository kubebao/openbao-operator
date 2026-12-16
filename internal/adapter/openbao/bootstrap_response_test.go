package openbao

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestBootstrapClientDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const target = "/other-endpoint"
		if r.URL.Path == target {
			redirected.Add(1)
			return
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	manager := NewClientManager(portopenbao.ClientConfig{RequestTimeout: time.Second})
	defer manager.Close()
	client, err := manager.FactoryFor("cluster-uid", nil).NewWithoutRedirects(server.URL)
	require.NoError(t, err)

	_, err = client.Health(t.Context())
	require.ErrorContains(t, err, "unexpected redirect status 307")
	_, err = client.BootstrapHealth(t.Context())
	require.ErrorContains(t, err, "unexpected redirect status 307")
	addr := netip.MustParseAddrPort(server.Listener.Addr().String()).Addr()
	_, err = client.SelfInitHealth(t.Context(), []netip.Addr{addr})
	require.ErrorContains(t, err, "unexpected redirect status 307")
	// Init extends the client timeout. The replacement client must retain the redirect policy.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = client.Init(ctx, InitRequest{})
	require.ErrorContains(t, err, "307")

	require.Zero(t, redirected.Load())
}

func TestSelfInitHealthPinsTheConnectionToTheVoter(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.TLS.ServerName != "example.com" || r.Method != http.MethodGet || r.URL.Path != apiPathSysHealth {
			t.Errorf("unexpected health request for %s %s with TLS name %q", r.Method, r.URL.Path, r.TLS.ServerName)
		}
		_, _ = io.WriteString(w, `{"initialized":true,"sealed":false}`)
	}))
	defer server.Close()
	manager := NewClientManager(portopenbao.ClientConfig{RequestTimeout: time.Second})
	defer manager.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := manager.FactoryFor("cluster-uid", ca, "example.com").New(server.URL)
	require.NoError(t, err)

	// Even a cached connection with a trusted certificate cannot satisfy
	// the address check for a different voter.
	_, err = client.BootstrapHealth(t.Context())
	require.NoError(t, err)
	other := netip.MustParseAddr("2001:db8::1")
	_, err = client.SelfInitHealth(t.Context(), []netip.Addr{other})
	require.ErrorContains(t, err, "does not match the bootstrap voter")
	require.EqualValues(t, 1, calls.Load())

	addr := netip.MustParseAddrPort(server.Listener.Addr().String()).Addr()
	health, err := client.SelfInitHealth(t.Context(), []netip.Addr{other, addr})
	require.NoError(t, err)
	require.True(t, health.Initialized)
	require.False(t, health.Sealed)
	require.EqualValues(t, 2, calls.Load())
}

func TestBootstrapResponsesAreBounded(t *testing.T) {
	for _, tt := range []struct {
		name  string
		limit int
		call  func(*Client, context.Context) error
	}{
		{
			name: "health", limit: maxHealthResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.Health(ctx)
				return err
			},
		},
		{
			name: "bootstrap health", limit: maxHealthResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.BootstrapHealth(ctx)
				return err
			},
		},
		{
			name: "init", limit: maxInitResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.Init(ctx, InitRequest{})
				return err
			},
		},
		{
			name: "autopilot write", limit: maxAutopilotConfigResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				return c.ConfigureRaftAutopilot(ctx, portopenbao.AutopilotConfig{})
			},
		},
		{
			name: "autopilot read", limit: maxAutopilotConfigResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.ReadRaftAutopilotConfig(ctx)
				return err
			},
		},
		{
			name: "raft configuration", limit: maxRaftStateResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.ReadRaftConfiguration(ctx)
				return err
			},
		},
		{
			name: "autopilot state", limit: maxRaftStateResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, err := c.ReadRaftAutopilotState(ctx)
				return err
			},
		},
		{
			name: "step-down", limit: maxStepDownResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				return c.StepDown(ctx)
			},
		},
		{
			name: "JWT login", limit: maxJWTLoginResponseBytes,
			call: func(c *Client, ctx context.Context) error {
				_, _, err := c.LoginJWT(ctx, "test-role", "test-jwt")
				return err
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := strings.NewReader("{}" + strings.Repeat(" ", tt.limit+100))
			body := &bootstrapTestBody{Reader: reader}
			// A RoundTripper exposes decoded bytes to the client without relying on Content-Length.
			client := &Client{
				baseURL: "https://bootstrap.example",
				auth:    newTokenAuthorizer("test-bootstrap-token"),
				httpClient: &http.Client{Transport: bootstrapTestTransport{
					response: &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: -1},
				}},
			}
			require.ErrorContains(t, tt.call(client, t.Context()), "response body exceeds")
			require.True(t, body.closed)
			require.Equal(t, 101, reader.Len(), "the oversized response must not be drained")
		})
	}
}

type bootstrapTestBody struct {
	io.Reader
	closed bool
}

func (b *bootstrapTestBody) Close() error {
	b.closed = true
	return nil
}

type bootstrapTestTransport struct {
	response *http.Response
}

func (t bootstrapTestTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return t.response, nil
}

func TestBootstrapHealthRequiresConsistentState(t *testing.T) {
	const (
		initialized = `{"initialized":true,"sealed":false}`
		pending     = `{"initialized":false,"sealed":true}`
		sealed      = `{"initialized":true,"sealed":true}`
	)
	for _, tt := range []struct {
		name string
		code int
		body string
		want *portopenbao.HealthStatus
	}{
		{"active", http.StatusOK, initialized, &portopenbao.HealthStatus{Initialized: true}},
		{"standby", http.StatusTooManyRequests, initialized, &portopenbao.HealthStatus{Initialized: true}},
		{"performance standby", 473, initialized, &portopenbao.HealthStatus{Initialized: true}},
		{"waiting for init", http.StatusNotImplemented, pending, &portopenbao.HealthStatus{Sealed: true}},
		{"sealed", http.StatusServiceUnavailable, sealed, &portopenbao.HealthStatus{Initialized: true, Sealed: true}},
		{"missing seal state", http.StatusOK, `{"initialized":true}`, nil},
		{"null seal state", http.StatusOK, `{"initialized":true,"sealed":null}`, nil},
		{"missing initialization state", http.StatusNotImplemented, `{"sealed":true}`, nil},
		{"invalid seal state", http.StatusOK, `{"initialized":true,"sealed":"false"}`, nil},
		{"missing body", http.StatusOK, "", nil},
		{"conflicting success", http.StatusOK, pending, nil},
		{"uninitialized and unsealed", http.StatusNotImplemented, `{"initialized":false,"sealed":false}`, nil},
		{"conflicting pending", http.StatusNotImplemented, initialized, nil},
		{"conflicting sealed", http.StatusServiceUnavailable, initialized, nil},
		{"server error", http.StatusInternalServerError, initialized, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			manager := NewClientManager(portopenbao.ClientConfig{RequestTimeout: time.Second})
			defer manager.Close()
			client, err := manager.FactoryFor("cluster-uid", nil).NewWithoutRedirects(server.URL)
			require.NoError(t, err)
			got, err := client.BootstrapHealth(t.Context())
			if tt.want == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
		})
	}
}
