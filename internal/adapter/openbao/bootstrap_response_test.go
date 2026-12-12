package openbao

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
	// Init extends the client timeout. The replacement client must retain the redirect policy.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = client.Init(ctx, InitRequest{})
	require.ErrorContains(t, err, "307")

	require.Zero(t, redirected.Load())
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
