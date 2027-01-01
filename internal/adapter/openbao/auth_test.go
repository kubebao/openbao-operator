package openbao

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInlineJWTAuthorizerRemovesStaleToken(t *testing.T) {
	t.Parallel()

	authorizer, err := newInlineJWTAuthorizer("operator-role", "jwt-token")
	if err != nil {
		t.Fatalf("newInlineJWTAuthorizer() error: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, apiPathRaftConfiguration, nil)
	req.Header.Set(headerVaultToken, "stale-token")

	if err := authorizer.authorize(req); err != nil {
		t.Fatalf("authorize() error: %v", err)
	}

	if req.Header.Get(headerVaultToken) != "" || req.Header.Get(headerInlineAuthPath) != inlineAuthJWTPath {
		t.Fatal("expected inline JWT auth to replace the stale token")
	}
}

func TestInlineJWTAuthorizerRequiresCredentials(t *testing.T) {
	t.Parallel()

	if _, err := newInlineJWTAuthorizer("", "jwt-token"); err == nil {
		t.Fatalf("expected error for empty role")
	}
	if _, err := newInlineJWTAuthorizer("operator-role", ""); err == nil {
		t.Fatalf("expected error for empty jwt")
	}
}

func TestTokenAuthorizerAddsTokenHeader(t *testing.T) {
	t.Parallel()

	authorizer := newTokenAuthorizer("s.token")
	req := httptest.NewRequest(http.MethodGet, "http://openbao.example/v1/sys/health", nil)

	if err := authorizer.authorize(req); err != nil {
		t.Fatalf("authorize() error: %v", err)
	}
	if got := req.Header.Get(headerVaultToken); got != "s.token" {
		t.Fatalf("%s=%q, expected s.token", headerVaultToken, got)
	}
}
