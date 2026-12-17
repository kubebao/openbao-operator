package openbao

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"golang.org/x/time/rate"
)

const (
	defaultRateLimitQPS   = 2.0
	defaultRateLimitBurst = 4

	// defaultCircuitBreakerFailureThreshold is intentionally conservative. With a per-cluster
	// rate limit of 2rps, 50 consecutive failures means we back off after ~25s of sustained
	// failure, which prevents spamming but still allows short blips to heal without tripping.
	defaultCircuitBreakerFailureThreshold = 50
	defaultCircuitBreakerOpenDuration     = 30 * time.Second
)

type circuitState int

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

type circuitBreaker struct {
	failures         int
	state            circuitState
	openUntil        time.Time
	halfOpenInFlight bool
}

// clientState manages rate limiting and circuit breaking for a cluster.
// It is owned by ClientManager for explicit lifecycle management.
type clientState struct {
	limiter *rate.Limiter

	mu       sync.Mutex
	breakers map[string]*circuitBreaker

	failureThreshold int
	openDuration     time.Duration

	jwtTokens *jwtTokenCache
}

// newClientState creates a new clientState with the given configuration.
// This is used by ClientManager for explicit state management.
func newClientState(cfg portopenbao.ClientConfig) *clientState {
	qps := cfg.RateLimitQPS
	if qps <= 0 {
		qps = defaultRateLimitQPS
	}
	burst := cfg.RateLimitBurst
	if burst <= 0 {
		burst = defaultRateLimitBurst
	}

	failureThreshold := cfg.CircuitBreakerFailureThreshold
	if failureThreshold <= 0 {
		failureThreshold = defaultCircuitBreakerFailureThreshold
	}
	openDuration := cfg.CircuitBreakerOpenDuration
	if openDuration <= 0 {
		openDuration = defaultCircuitBreakerOpenDuration
	}

	return &clientState{
		limiter:          rate.NewLimiter(rate.Limit(qps), burst),
		breakers:         make(map[string]*circuitBreaker),
		failureThreshold: failureThreshold,
		openDuration:     openDuration,
		jwtTokens:        newJWTTokenCache(),
	}
}

func (s *clientState) requestKey(req *http.Request) string {
	if req == nil || req.URL == nil {
		return metricLabelUnknown
	}
	host := req.URL.Host
	if host == "" {
		host = "unknown-host"
	}
	path := req.URL.Path
	if path == "" {
		path = "/"
	}
	return fmt.Sprintf("%s %s %s", host, req.Method, path)
}

func (s *clientState) allow(ctx context.Context, req *http.Request) error {
	if s == nil {
		return nil
	}

	reqKey := s.requestKey(req)

	now := time.Now()
	s.mu.Lock()
	br := s.breakers[reqKey]
	if br == nil {
		br = &circuitBreaker{state: circuitClosed}
		s.breakers[reqKey] = br
	}

	switch br.state {
	case circuitOpen:
		if now.Before(br.openUntil) {
			until := br.openUntil
			s.mu.Unlock()
			return operatorerrors.WrapTransientRemoteOverloaded(
				fmt.Errorf("openbao circuit breaker open for %s (retry after %s)", reqKey, time.Until(until).Truncate(time.Second)),
			)
		}
		br.state = circuitHalfOpen
		br.halfOpenInFlight = false
	case circuitHalfOpen:
		if br.halfOpenInFlight {
			s.mu.Unlock()
			return operatorerrors.WrapTransientRemoteOverloaded(
				fmt.Errorf("openbao circuit breaker half-open (probe in-flight) for %s", reqKey),
			)
		}
	case circuitClosed:
	}

	wasHalfOpenProbe := false
	if br.state == circuitHalfOpen {
		br.halfOpenInFlight = true
		wasHalfOpenProbe = true
	}
	s.mu.Unlock()

	if err := s.limiter.Wait(ctx); err != nil {
		if wasHalfOpenProbe {
			s.mu.Lock()
			br.halfOpenInFlight = false
			s.mu.Unlock()
		}
		return err
	}

	return nil
}

func (s *clientState) after(req *http.Request, success bool) {
	if s == nil {
		return
	}

	reqKey := s.requestKey(req)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	br := s.breakers[reqKey]
	if br == nil {
		br = &circuitBreaker{state: circuitClosed}
		s.breakers[reqKey] = br
	}

	switch br.state {
	case circuitHalfOpen:
		br.halfOpenInFlight = false
		if success {
			br.state = circuitClosed
			br.failures = 0
			br.openUntil = time.Time{}
			return
		}
		br.state = circuitOpen
		br.failures = s.failureThreshold
		br.openUntil = now.Add(s.openDuration)
		return
	case circuitOpen:
		// Keep open; allow() handles transition to half-open when openUntil expires.
		if success {
			// Receiving a "success" while open is unexpected because allow() blocks, but
			// be defensive and close the circuit to avoid stuck-open behavior.
			br.state = circuitClosed
			br.failures = 0
			br.openUntil = time.Time{}
		}
		return
	case circuitClosed:
		if success {
			br.failures = 0
			return
		}
		br.failures++
		if br.failures >= s.failureThreshold {
			br.state = circuitOpen
			br.openUntil = now.Add(s.openDuration)
		}
		return
	default:
	}
}

func (c *Client) newRequest(ctx context.Context, method string, path string, body io.Reader) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
}

func (c *Client) hasAuth() bool {
	return c != nil && c.auth != nil && c.auth.requiresAuth()
}

func (c *Client) authorize(req *http.Request) error {
	if c == nil || c.auth == nil {
		return nil
	}
	return c.auth.authorize(req)
}

func (c *Client) requireAuth(operation string) error {
	if c.hasAuth() {
		return nil
	}
	return fmt.Errorf("authentication required for %s", operation)
}

func (c *Client) doRequest(req *http.Request, httpClient *http.Client, op string) (*http.Response, error) {
	if httpClient == nil {
		httpClient = c.httpClient
	}

	if c.state != nil {
		if err := c.state.allow(req.Context(), req); err != nil {
			return nil, err
		}
	}

	started := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		recordClientRequest(req, 0, "error", time.Since(started))
		wrapped := fmt.Errorf("%s: %w", op, err)
		if c.state != nil {
			c.state.after(req, false)
		}
		if operatorerrors.IsTransientConnection(err) {
			return nil, operatorerrors.WrapTransientConnection(wrapped)
		}
		return nil, wrapped
	}
	recordClientRequest(req, resp.StatusCode, clientRequestResult(resp.StatusCode), time.Since(started))
	return resp, nil
}

func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func (c *Client) doAndReadAll(req *http.Request, httpClient *http.Client, op string) (int, []byte, error) {
	return c.doAndReadResponse(req, httpClient, op, 0)
}

// doAndReadResponse bounds the decoded response when maxBytes is positive.
// It closes an oversized body without reading the remainder.
func (c *Client) doAndReadResponse(
	req *http.Request, httpClient *http.Client, op string, maxBytes int64,
) (int, []byte, error) {
	resp, err := c.doRequest(req, httpClient, op)
	if err != nil {
		return 0, nil, err
	}

	var reader io.Reader = resp.Body
	if maxBytes > 0 {
		defer func() { _ = resp.Body.Close() }()
		reader = io.LimitReader(resp.Body, maxBytes+1)
	} else {
		defer drainAndClose(resp)
	}

	body, err := io.ReadAll(reader)
	if err != nil {
		if c.state != nil {
			c.state.after(req, false)
		}
		wrapped := fmt.Errorf("%s: failed to read response body: %w", op, err)
		if operatorerrors.IsTransientConnection(err) {
			return 0, nil, operatorerrors.WrapTransientConnection(wrapped)
		}
		return 0, nil, wrapped
	}
	if maxBytes > 0 && int64(len(body)) > maxBytes {
		if c.state != nil {
			c.state.after(req, false)
		}
		return 0, nil, fmt.Errorf("%s: response body exceeds %d bytes", op, maxBytes)
	}

	// The health endpoint encodes state in HTTP status codes (sealed, standby, etc.),
	// so we must not classify 429/5xx responses as overload.
	if req.URL != nil && req.URL.Path != apiPathSysHealth {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			if c.state != nil {
				c.state.after(req, false)
			}
			return 0, nil, operatorerrors.WrapTransientRemoteOverloaded(portopenbao.NewAPIError(op, resp.StatusCode, body))
		}
	}

	if c.state != nil {
		c.state.after(req, true)
	}
	return resp.StatusCode, body, nil
}

// clientForContextDeadline returns a clone of the default HTTP client with a timeout
// extended to match the remaining context deadline when that deadline is longer.
// This is used for operations like init where the caller deliberately provides a
// longer per-call timeout than the global default request timeout.
func (c *Client) clientForContextDeadline(ctx context.Context) *http.Client {
	if c == nil || c.httpClient == nil || ctx == nil {
		return nil
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}

	if c.httpClient.Timeout == 0 || c.httpClient.Timeout >= remaining {
		return nil
	}

	client := *c.httpClient
	client.Timeout = remaining
	return &client
}
