package openbao

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	testJWTLoginToken  = "token"
	testJWTCachedToken = "cached-token"
)

func newTestClientFactory(template ClientConfig) *ClientFactory {
	return newClientFactoryWithState(template, newClientState(template))
}

func TestClientFactory_New_NilReceiver(t *testing.T) {
	var factory *ClientFactory

	if _, err := factory.New("http://example"); err == nil {
		t.Fatalf("expected error for nil factory")
	}
}

func TestClientFactory_NewWithToken_UsesProvidedValues(t *testing.T) {
	factory := newTestClientFactory(ClientConfig{
		BaseURL: "http://should-not-be-used",
		Token:   "should-not-be-used",
	})

	client, err := factory.NewWithToken("http://example", "s.token")
	if err != nil {
		t.Fatalf("NewWithToken() error: %v", err)
	}

	if got := client.BaseURL(); got != "http://example" {
		t.Fatalf("BaseURL()=%q, expected %q", got, "http://example")
	}
	if got := client.Token(); got != "s.token" {
		t.Fatalf("Token()=%q, expected %q", got, "s.token")
	}
}

func TestClientFactory_New_InvalidCACert(t *testing.T) {
	factory := newTestClientFactory(ClientConfig{
		CACert: []byte("not a cert"),
	})

	if _, err := factory.New("http://example"); err == nil {
		t.Fatalf("expected error for invalid CA cert")
	}
}

func TestClientFactory_LoginJWT(t *testing.T) {
	t.Parallel()

	type requestBody struct {
		Role string `json:"role"`
		JWT  string `json:"jwt"`
	}

	handlerErrors := newHTTPHandlerErrors(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			handlerErrors.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != apiPathAuthJWTLogin {
			handlerErrors.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			handlerErrors.Errorf("Content-Type=%q, expected application/json", got)
		}

		var body requestBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			handlerErrors.Errorf("failed to decode request body: %v", err)
		}
		if body.Role != "role" || body.JWT != "jwt" {
			handlerErrors.Errorf("unexpected body: %#v", body)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, testJWTLoginToken)
	}))
	defer server.Close()

	factory := newTestClientFactory(ClientConfig{})

	token, err := factory.LoginJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("LoginJWT() error: %v", err)
	}
	if token != testJWTLoginToken {
		t.Fatalf("LoginJWT()=%q, expected %q", token, testJWTLoginToken)
	}
}

func TestClientFactory_NewWithJWT(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPathAuthJWTLogin {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, testJWTLoginToken)
	}))
	defer server.Close()

	factory := newTestClientFactory(ClientConfig{})
	client, err := factory.NewWithJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("NewWithJWT() error: %v", err)
	}
	if got := client.Token(); got != "" {
		t.Fatalf("Token()=%q, expected empty token for inline auth", got)
	}
	if got := client.auth.kind(); got != "inline-jwt" {
		t.Fatalf("auth.kind()=%q, expected inline-jwt", got)
	}
}

func TestClientFactory_NewWithJWT_NilReceiver(t *testing.T) {
	var factory *ClientFactory

	if _, err := factory.NewWithJWT(context.Background(), "http://example", "role", "jwt"); err == nil {
		t.Fatalf("expected error for nil factory")
	}
}

func TestClientFactory_NewWithJWT_StandardStrategy(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPathAuthJWTLogin {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, testJWTLoginToken)
	}))
	defer server.Close()

	factory := newTestClientFactory(ClientConfig{JWTAuthStrategy: portopenbao.JWTAuthStrategyStandard})
	client, err := factory.NewWithJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("NewWithJWT() error: %v", err)
	}
	if got := client.Token(); got != testJWTLoginToken {
		t.Fatalf("Token()=%q, expected %q", got, testJWTLoginToken)
	}
}

func TestClientFactory_New_ReusesHTTPClient(t *testing.T) {
	factory := newTestClientFactory(ClientConfig{})
	url1 := "http://example.com/1"
	url2 := "http://example.com/2"

	// Create first client
	client1, err := factory.New(url1)
	if err != nil {
		t.Fatalf("New(url1) error: %v", err)
	}

	// Create second client for SAME url
	client2, err := factory.New(url1)
	if err != nil {
		t.Fatalf("New(url1) again error: %v", err)
	}

	// Check underlying HTTP client identity (pointer comparison)
	// We access the unexported field via reflection or assuming we can't...
	// Wait, we can't access unexported fields in tests unless in same package.
	// We ARE in package openbao.
	if client1.httpClient != client2.httpClient {
		t.Errorf("New(url1) did not reuse http.Client; got %p and %p", client1.httpClient, client2.httpClient)
	}

	// Create third client for DIFFERENT url
	client3, err := factory.New(url2)
	if err != nil {
		t.Fatalf("New(url2) error: %v", err)
	}

	if client1.httpClient == client3.httpClient {
		t.Errorf("New(url2) reused http.Client from url1; got %p", client1.httpClient)
	}
}

func TestClientFactory_LoginJWT_Caching(t *testing.T) {
	t.Parallel()

	var loginRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == apiPathAuthJWTLogin {
			atomic.AddInt32(&loginRequests, 1)
			w.Header().Set("Content-Type", "application/json")
			// Return a token with 12s TTL (2s valid cache, given 10s buffer)
			_, _ = w.Write([]byte(`{"auth":{"client_token":"` + testJWTCachedToken + `","ttl":12}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	factory := newTestClientFactory(ClientConfig{})

	// First login - hits server
	token, err := factory.LoginJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("LoginJWT error: %v", err)
	}
	if token != testJWTCachedToken {
		t.Errorf("unexpected token: %s", token)
	}
	if count := atomic.LoadInt32(&loginRequests); count != 1 {
		t.Errorf("expected 1 login request, got %d", count)
	}

	// Second login immediately - uses cache
	token, err = factory.LoginJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("LoginJWT 2 error: %v", err)
	}
	if token != testJWTCachedToken {
		t.Errorf("unexpected token 2: %s", token)
	}
	if count := atomic.LoadInt32(&loginRequests); count != 1 {
		t.Errorf("expected 1 login request, got %d (cache not used)", count)
	}

	// Wait for cache to expire (TTL 12s - 10s buffer = 2s valid). Wait 2.5s.
	time.Sleep(2500 * time.Millisecond)

	// Third login - expires, hits server
	_, err = factory.LoginJWT(context.Background(), server.URL, "role", "jwt")
	if err != nil {
		t.Fatalf("LoginJWT 3 error: %v", err)
	}
	if count := atomic.LoadInt32(&loginRequests); count != 2 {
		t.Errorf("expected 2 login requests, got %d (cache not expired?)", count)
	}
}

func TestClientManager_LoginJWT_CacheSharedAcrossFactories(t *testing.T) {
	t.Parallel()

	var loginRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPathAuthJWTLogin {
			http.NotFound(w, r)
			return
		}
		count := atomic.AddInt32(&loginRequests, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":"token-%d","ttl":3600}}`, count)
	}))
	defer server.Close()

	mgr := NewClientManager(ClientConfig{})
	defer mgr.Close()

	f1 := mgr.FactoryFor("ns/cluster", nil)
	f2 := mgr.FactoryFor("ns/cluster", nil)

	token, err := f1.LoginJWT(context.Background(), server.URL, "role", "jwt-a")
	if err != nil {
		t.Fatalf("LoginJWT() error: %v", err)
	}
	if token != "token-1" {
		t.Fatalf("LoginJWT() token=%q, want token-1", token)
	}

	token, err = f2.LoginJWT(context.Background(), server.URL, "role", "jwt-a")
	if err != nil {
		t.Fatalf("LoginJWT() with second factory error: %v", err)
	}
	if token != "token-1" {
		t.Fatalf("LoginJWT() with second factory token=%q, want token-1", token)
	}
	if count := atomic.LoadInt32(&loginRequests); count != 1 {
		t.Fatalf("expected shared cache to reuse token across factories, got %d login requests", count)
	}

	token, err = f2.LoginJWT(context.Background(), server.URL, "role", "jwt-b")
	if err != nil {
		t.Fatalf("LoginJWT() with rotated JWT error: %v", err)
	}
	if token != "token-2" {
		t.Fatalf("LoginJWT() with rotated JWT token=%q, want token-2", token)
	}
	if count := atomic.LoadInt32(&loginRequests); count != 2 {
		t.Fatalf("expected rotated JWT to get a fresh OpenBao token, got %d login requests", count)
	}
}

func TestClientFactory_LoginJWT_CollapsesConcurrentCacheMisses(t *testing.T) {
	t.Parallel()

	var loginRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPathAuthJWTLogin {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&loginRequests, 1)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"auth":{"client_token":"` + testJWTCachedToken + `","ttl":3600}}`))
	}))
	defer server.Close()

	factory := newTestClientFactory(ClientConfig{})
	start := make(chan struct{})
	errs := make(chan error, 16)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, err := factory.LoginJWT(context.Background(), server.URL, "role", "jwt")
			if err != nil {
				errs <- err
				return
			}
			if token != testJWTCachedToken {
				errs <- fmt.Errorf("token=%q, want %s", token, testJWTCachedToken)
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if count := atomic.LoadInt32(&loginRequests); count != 1 {
		t.Fatalf("expected one JWT login for concurrent cache miss, got %d", count)
	}
}

func TestClientFactory_VoterHealthDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var redirected atomic.Int32
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		_, _ = fmt.Fprint(w, `{"version":"2.7.2"}`)
	}))
	defer leader.Close()
	voter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, leader.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer voter.Close()

	factory := newTestClientFactory(ClientConfig{SmartClientDisabled: true})
	direct, err := factory.NewWithoutRedirects(voter.URL)
	if err != nil {
		t.Fatal(err)
	}
	if health, err := direct.Health(t.Context()); err == nil || redirected.Load() != 0 {
		t.Fatalf("voter redirect returned health=%v error=%v leader requests=%d", health, err, redirected.Load())
	}

	// Creating a voter client must leave the shared factory's normal policy intact.
	normal, err := factory.New(voter.URL)
	if err != nil {
		t.Fatal(err)
	}
	health, err := normal.Health(t.Context())
	if err != nil || health.Version != "2.7.2" || redirected.Load() != 1 {
		t.Fatalf("normal client returned health=%v error=%v leader requests=%d", health, err, redirected.Load())
	}
}
