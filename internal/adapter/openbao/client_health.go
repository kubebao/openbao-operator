package openbao

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// Health returns a small JSON object. A successful step-down normally has no body.
const (
	maxHealthResponseBytes   = 64 * 1024
	maxStepDownResponseBytes = 64 * 1024
)

// LeaderStatusResponse represents the response from GET /v1/sys/leader.
type LeaderStatusResponse struct {
	HAEnabled            bool   `json:"ha_enabled"`
	IsSelf               bool   `json:"is_self"`
	LeaderAddress        string `json:"leader_address"`
	LeaderClusterAddress string `json:"leader_cluster_address"`
}

// Health queries the OpenBao health endpoint and returns the current node state.
// This endpoint does not require authentication by default.
func (c *Client) Health(ctx context.Context) (*portopenbao.HealthStatus, error) {
	_, body, err := c.readHealth(ctx)
	if err != nil {
		return nil, err
	}
	var health portopenbao.HealthStatus
	if err := json.Unmarshal(body, &health); err != nil {
		return nil, fmt.Errorf("failed to parse health response: %w", err)
	}

	return &health, nil
}

// SelfInitHealth restricts the health check to the verified voter's addresses.
// Keep DNS discovery and TLS verification. Check each resolved address just
// before connecting so the dialer can still try the other IP family.
func (c *Client) SelfInitHealth(ctx context.Context, podIPs []netip.Addr) (*portopenbao.HealthStatus, error) {
	base, ok := c.httpClient.Transport.(*http.Transport)
	if !ok || base.TLSClientConfig == nil {
		return nil, fmt.Errorf("self-init health requires a TLS transport")
	}
	dialer := &net.Dialer{
		Timeout: base.TLSHandshakeTimeout,
		ControlContext: func(_ context.Context, _ string, address string, _ syscall.RawConn) error {
			peer, err := netip.ParseAddrPort(address)
			if err != nil || !slices.Contains(podIPs, peer.Addr().Unmap()) {
				return fmt.Errorf("self-init health address does not match the bootstrap voter")
			}
			return nil
		},
	}

	// A connection previously opened by the shared transport has not passed
	// this Pod's address check.
	local := c.withoutRedirects()
	local.httpClient.Transport = &http.Transport{
		DialContext:         dialer.DialContext,
		TLSClientConfig:     base.TLSClientConfig.Clone(),
		TLSHandshakeTimeout: base.TLSHandshakeTimeout,
		DisableKeepAlives:   true,
	}
	return local.BootstrapHealth(ctx)
}

// BootstrapHealth reads the two fields needed before initialization and scale-out.
// Missing fields must not default to an uninitialized or unsealed server.
func (c *Client) BootstrapHealth(ctx context.Context) (*portopenbao.HealthStatus, error) {
	code, body, err := c.readHealth(ctx)
	if err != nil {
		return nil, err
	}

	var state struct {
		Initialized *bool `json:"initialized"`
		Sealed      *bool `json:"sealed"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return nil, fmt.Errorf("failed to parse bootstrap health response: %w", err)
	}
	if state.Initialized == nil || state.Sealed == nil {
		return nil, fmt.Errorf("bootstrap health response lacks initialization or seal state")
	}

	health := &portopenbao.HealthStatus{Initialized: *state.Initialized, Sealed: *state.Sealed}
	switch code {
	case http.StatusOK, http.StatusTooManyRequests, 473: // Active or standby.
		if health.Initialized && !health.Sealed {
			return health, nil
		}
	case http.StatusNotImplemented:
		if !health.Initialized && health.Sealed {
			return health, nil
		}
	case http.StatusServiceUnavailable:
		if health.Initialized && health.Sealed {
			return health, nil
		}
	}
	return nil, fmt.Errorf("unexpected bootstrap health status %d for the reported initialization and seal state", code)
}

func (c *Client) readHealth(ctx context.Context) (int, []byte, error) {
	req, err := c.newRequest(ctx, http.MethodGet, apiPathSysHealth, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create health request: %w", err)
	}
	if c.hasAuth() {
		if err := c.authorize(req); err != nil {
			return 0, nil, fmt.Errorf("failed to authorize health request: %w", err)
		}
	}

	statusCode, body, err := c.doAndReadResponse(req, nil, "failed to query health endpoint", maxHealthResponseBytes)
	if err != nil {
		return 0, nil, err
	}
	if statusCode == http.StatusForbidden {
		return 0, nil, fmt.Errorf("health check forbidden: check operator permissions: %w",
			portopenbao.NewAPIError("health check request failed", statusCode, body),
		)
	}
	if statusCode >= 300 && statusCode < 400 {
		return 0, nil, fmt.Errorf("health endpoint returned unexpected redirect status %d", statusCode)
	}
	return statusCode, body, nil
}

// IsLeader determines if the connected node is the Raft leader.
func (c *Client) IsLeader(ctx context.Context) (bool, error) {
	health, err := c.Health(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check leader status: %w", err)
	}
	return health.Initialized && !health.Sealed && !health.Standby && !health.PerformanceStandby, nil
}

// StepDown requests the leader to step down and trigger a new election.
func (c *Client) StepDown(ctx context.Context) error {
	prepared, err := c.prepareStepDown(ctx)
	if err != nil {
		return err
	}
	return prepared.StepDownLeader(ctx)
}

// PrepareLocalStepDown completes login before the caller rechecks its authority.
// If the selected Pod loses leadership, it must not forward or redirect the PUT.
func (c *Client) PrepareLocalStepDown(ctx context.Context) (portopenbao.LeaderStepDown, error) {
	prepared, err := c.withoutRedirects().prepareStepDown(ctx)
	if err != nil {
		return nil, err
	}
	prepared.request.Header.Set("X-Vault-No-Request-Forwarding", "true")
	return prepared, nil
}

type preparedStepDown struct {
	client  *Client
	request *http.Request
}

func (c *Client) prepareStepDown(ctx context.Context) (*preparedStepDown, error) {
	if err := c.requireAuth("step-down operation"); err != nil {
		return nil, err
	}

	req, err := c.newRequest(ctx, http.MethodPut, apiPathSysStepDown, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create step-down request: %w", err)
	}
	if err := c.authorizeStepDown(req); err != nil {
		return nil, fmt.Errorf("failed to authorize step-down request: %w", err)
	}
	return &preparedStepDown{client: c, request: req}, nil
}

func (p *preparedStepDown) StepDownLeader(ctx context.Context) error {
	statusCode, body, err := p.client.doAndReadResponse(
		p.request.Clone(ctx), nil, "failed to execute step-down request", maxStepDownResponseBytes,
	)
	if err != nil {
		return err
	}
	if statusCode != http.StatusNoContent && statusCode != http.StatusOK {
		return portopenbao.NewAPIError("step-down request failed", statusCode, body)
	}

	return nil
}

func (c *Client) authorizeStepDown(req *http.Request) error {
	if req == nil {
		return fmt.Errorf("request is required")
	}
	inlineAuth, ok := c.auth.(inlineJWTAuthorizer)
	if !ok {
		return c.authorize(req)
	}

	// OpenBao checks sys/step-down permissions against a persisted token entry,
	// so inline auth cannot satisfy this endpoint's sudo/root policy check.
	token, _, err := c.LoginJWT(req.Context(), inlineAuth.role, inlineAuth.jwt)
	if err != nil {
		return fmt.Errorf("failed to authenticate using standard JWT for step-down request: %w", err)
	}
	req.Header.Set(headerVaultToken, token)
	req.Header.Del(headerInlineAuthPath)
	req.Header.Del(headerInlineAuthOperation)
	req.Header.Del(headerInlineAuthParameterRole)
	req.Header.Del(headerInlineAuthParameterJWT)
	return nil
}

// LeaderStatus queries the OpenBao leader endpoint and returns the leader status.
func (c *Client) LeaderStatus(ctx context.Context) (*LeaderStatusResponse, error) {
	req, err := c.newRequest(ctx, http.MethodGet, apiPathSysLeader, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create leader status request: %w", err)
	}

	_, body, err := c.doAndReadAll(req, nil, "failed to query leader status endpoint")
	if err != nil {
		return nil, err
	}

	var leaderStatus LeaderStatusResponse
	if err := json.Unmarshal(body, &leaderStatus); err != nil {
		return nil, fmt.Errorf("failed to parse leader status response: %w", err)
	}

	return &leaderStatus, nil
}

// IsHealthy returns true if the node is initialized, unsealed, and reachable.
func (c *Client) IsHealthy(ctx context.Context) (bool, error) {
	health, err := c.Health(ctx)
	if err != nil {
		return false, err
	}
	if !health.Initialized || health.Sealed {
		return false, nil
	}
	if health.Standby {
		leaderStatus, err := c.LeaderStatus(ctx)
		if err != nil {
			return false, nil
		}
		if leaderStatus.LeaderAddress == "" {
			return false, nil
		}
	}

	return true, nil
}

// IsSealed checks if the OpenBao cluster is sealed.
func (c *Client) IsSealed(ctx context.Context) (bool, error) {
	health, err := c.Health(ctx)
	if err != nil {
		return false, err
	}
	return health.Sealed, nil
}

// StepDownLeader requests the leader to step down and trigger a new election.
func (c *Client) StepDownLeader(ctx context.Context) error {
	return c.StepDown(ctx)
}
