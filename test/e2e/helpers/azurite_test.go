package helpers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"k8s.io/client-go/rest"
)

func TestCreateAzuriteContainerViaProxy(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		status  int
		code    string
		wantErr bool
	}{
		{name: "created", status: http.StatusCreated},
		{name: "already exists", status: http.StatusConflict, code: "ContainerAlreadyExists"},
		{name: "other conflict", status: http.StatusConflict, code: "ContainerBeingDeleted", wantErr: true},
		{name: "access denied", status: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const path = "/cluster/api/v1/namespaces/azure/services/http:azurite:blob/proxy/devstoreaccount1/openbao-backups"
				if r.Method != http.MethodPut || r.URL.Path != path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				query := r.URL.Query()
				if query.Get("restype") != "container" || query.Get("ss") != "b" || query.Get("srt") != "c" ||
					query.Get("sp") != "c" || query.Get("sig") == "" || query.Get("se") == "" {
					t.Error("expected a signed request limited to blob container creation")
				}
				if tt.code != "" {
					w.Header().Set("x-ms-error-code", tt.code)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte("private response body"))
			}))
			defer server.Close()

			cfg := DefaultAzuriteConfig()
			cfg.Namespace = "azure"
			err := CreateAzuriteContainerViaProxy(t.Context(), &rest.Config{Host: server.URL + "/cluster/"}, cfg, "openbao-backups")
			if (err != nil) != tt.wantErr {
				t.Fatalf("got error %v, want error %t", err, tt.wantErr)
			}
			if err != nil && (strings.Contains(err.Error(), "sig=") || strings.Contains(err.Error(), "private response body")) {
				t.Error("setup error exposed the signed query or response body")
			}
		})
	}
}

type azuriteProxy struct {
	calls   int
	readyAt int
}

func (p *azuriteProxy) RoundTrip(*http.Request) (*http.Response, error) {
	p.calls++
	status := http.StatusServiceUnavailable
	if p.calls == p.readyAt {
		status = http.StatusCreated
	}
	return &http.Response{StatusCode: status, Body: http.NoBody}, nil
}

func TestCreateAzuriteContainerWaitsForEndpoints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultAzuriteConfig()
		cfg.Namespace = "azure"
		proxy := &azuriteProxy{readyAt: 2}
		api := &rest.Config{Host: "https://api.example.test", Transport: proxy}
		if err := CreateAzuriteContainerViaProxy(t.Context(), api, cfg, "openbao-backups"); err != nil {
			t.Fatalf("create container after Service becomes ready: %v", err)
		}
		if proxy.calls != 2 {
			t.Fatalf("got %d requests, want 2", proxy.calls)
		}
		// The Service stays unavailable for the next container.
		err := CreateAzuriteContainerViaProxy(t.Context(), api, cfg, "second-container")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want setup deadline", err)
		}
	})
}
