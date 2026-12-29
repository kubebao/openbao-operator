package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/control"
)

func TestRecoverWithoutRepeatingPatch(t *testing.T) {
	t.Parallel()
	for _, name := range controlCommands {
		t.Run(name, func(t *testing.T) {
			for _, failure := range []string{"response", "json", "text", "response and output"} {
				t.Run(failure, func(t *testing.T) { testRecovery(t, name, failure) })
			}
		})
	}
}

func testRecovery(t *testing.T, name, failure string) {
	t.Helper()
	backend, patches := controlAPI(t, name, "kubebao.org", failure == "response" || failure == "response and output")
	file := filepath.Join(t.TempDir(), "original request.json")
	var before atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			saved, err := control.ReadRequest(t.Context(), file)
			if err != nil || saved.Target().Identity.UID != "cluster" || (saved.Restart != nil) != (name == "restart") ||
				r.URL.RawQuery != "" {
				t.Errorf("wrong or missing request before PATCH: %v", err)
			}
			before.Store(true)
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	defer api.Close()
	cfg := statusConfig(t, api.URL)
	inv := targetInvocation("kubectl-portable", "kubebao.org")
	args := append(strings.Fields(name), "--kubeconfig", cfg, "--submit", "--request-file", file)
	var out, diag bytes.Buffer
	var writer io.Writer = failingWriter{}
	if failure != "text" {
		args = append(args, "-o", "json")
	}
	if failure == "response" {
		writer = &out
	}
	code := Execute(t.Context(), inv, args, writer, &diag)
	if !before.Load() || patches.Load() != 1 {
		t.Fatalf("submission ordering or count failed: %d %d %s", code, patches.Load(), &diag)
	}
	const observe = "kubectl kubebao --portable --target payments-prod cluster observe --request-file REQUEST --kubeconfig FILE"
	var original observationResult
	if failure == "response" {
		if code != 3 || json.Unmarshal(out.Bytes(), &original) != nil || original.ResultCode != "unknown" ||
			!bytes.Contains(original.Submission, []byte(`"outcome":"unknown"`)) || original.Assessment != nil {
			t.Fatalf("lost response: exit %d %s %s", code, &out, &diag)
		}
	} else if code != 1 || !strings.Contains(diag.String(), "output unavailable") ||
		!strings.Contains(diag.String(), observe) ||
		!strings.Contains(diag.String(), "Do not resubmit") || strings.Contains(diag.String(), cfg) ||
		strings.Contains(diag.String(), file) {
		t.Fatalf("broken output: exit %d %s", code, &diag)
	}
	data := privateRequestContents(t, file, cfg, api.URL)
	var saved struct{ Control, Restart json.RawMessage }
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	plan := saved.Control
	if name == "restart" {
		plan = saved.Restart
	}
	out.Reset()
	diag.Reset()
	args = []string{"observe", "--request-file", file, "--kubeconfig", cfg, "--wait", "--wait-timeout", "2s", "-o", "json"}
	code = Execute(t.Context(), inv, args, &out, &diag)
	var later observationResult
	if code != 0 || json.Unmarshal(out.Bytes(), &later) != nil || !later.ReadOnly || later.ResultCode != "observed" ||
		later.Submission != nil || later.Assessment == nil || !bytes.Equal(later.Plan, plan) || patches.Load() != 1 ||
		failure == "response" && !bytes.Equal(original.Plan, plan) || !bytes.Equal(data, privateRequestContents(t, file, cfg, api.URL)) {
		t.Fatalf("recovery changed the plan or submitted twice: exit %d %s %s", code, &out, &diag)
	}
}

func TestRecoveryGuidanceWithoutNamedTarget(t *testing.T) {
	t.Parallel()
	for entry, prefix := range map[string]string{
		"":                 "kubebao-cluster",
		"kubebao":          "kubebao cluster",
		"kubectl":          "kubectl kubebao cluster",
		"kubebao-portable": "kubebao --portable cluster",
		"kubectl-portable": "kubectl kubebao --portable cluster",
	} {
		term := &terminal{entry: entry}
		err := term.controlOutputError(io.ErrClosedPipe, &control.Result{Requests: 1})
		want := prefix + " observe --request-file REQUEST --kubeconfig FILE --context CONTEXT"
		if !strings.HasSuffix(err.Error(), want) {
			t.Errorf("entry %q: expected %q at end of %q", entry, want, err)
		}
	}
}

func TestRequestCollisionCannotSubmit(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pause", "restart"} {
		backend, patches := controlAPI(t, name, "kubebao.org", false)
		for _, timing := range []string{"before", "during", "dangling-link", "directory", "missing-directory"} {
			t.Run(name+"/"+timing, func(t *testing.T) {
				testRequestCollision(t, name, timing, backend, patches)
			})
		}
	}
}

func testRequestCollision(t *testing.T, name, timing string, backend *httptest.Server, patches *atomic.Int32) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "request.json")
	create := func() {
		if err := os.WriteFile(path, []byte("existing"), 0o600); err != nil {
			t.Error(err)
		}
	}
	switch timing {
	case "before":
		create()
	case "directory":
		path = t.TempDir()
	case "missing-directory":
		path = filepath.Join(path, "missing", "file")
	case "dangling-link":
		if err := os.Symlink(path+".missing", path); err != nil {
			t.Fatal(err)
		}
	}
	var reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if timing == "during" && strings.HasSuffix(r.URL.Path, "/prod") {
			create()
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	defer api.Close()
	var out, diag bytes.Buffer
	args := []string{name, "--submit", "--request-file", path, "--kubeconfig", statusConfig(t, api.URL), "-o", "json"}
	code := Execute(t.Context(), targetInvocation("kubebao", "kubebao.org"), args, &out, &diag)
	if code != 1 || patches.Load() != 0 || timing != "during" && reads.Load() != 0 ||
		timing == "during" && !strings.Contains(out.String(), `"resultCode":"request_not_saved"`) {
		t.Errorf("unsafe request output: exit %d %s %s", code, &out, &diag)
	}
	if timing == "before" || timing == "during" {
		//nolint:gosec // Read the same fixture in t.TempDir to check preservation after a collision.
		if data, err := os.ReadFile(path); err != nil || string(data) != "existing" {
			t.Errorf("changed existing file: %v", err)
		}
	}
}

func TestControlCancelledBeforeAccess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, name := range controlCommands {
		var out, diag bytes.Buffer
		args := append(strings.Fields(name), "--submit", "--request-file", t.TempDir(), "--kubeconfig", "/missing/config")
		code := Execute(ctx, targetInvocation("kubebao", "kubebao.org"), args, &out, &diag)
		if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), context.Canceled.Error()) {
			t.Fatalf("cancelled control accessed file or credentials: %s %d %s", name, code, &diag)
		}
	}
}

func TestControlRequiresFreshTargetEvidence(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"uid", "name", "namespace", "apiVersion", "generation", "resourceVersion", "deletionTimestamp"} {
		t.Run(field, func(t *testing.T) {
			cluster := (&restartFixture{group: "openbao.org", generation: 1}).cluster()
			meta := cluster["metadata"].(map[string]any)
			switch field {
			case "name", "namespace":
				meta[field] = "other"
			case "apiVersion":
				cluster[field] = "kubebao.org/v1alpha1"
			case "deletionTimestamp":
				meta[field] = "2026-11-11T12:00:00Z"
			default:
				delete(meta, field)
			}
			api := statusServer(t, "context-namespace", func(w http.ResponseWriter, _ *http.Request) { restartJSON(t, w, cluster) })
			cfg := statusConfig(t, api.URL)
			file := filepath.Join(t.TempDir(), "request.json")
			for _, name := range controlCommands {
				var out, diag bytes.Buffer
				args := append(strings.Fields(name), "--kubeconfig", cfg, "--submit", "--request-file", file, "-o", "json")
				code := Execute(t.Context(), targetInvocation("kubebao", "openbao.org"), args, &out, &diag)
				var result observationResult
				if code != 3 || json.Unmarshal(out.Bytes(), &result) != nil || result.Submission != nil || result.Plan != nil {
					t.Errorf("%s acted on an invalid %s: %d %s %s", name, field, code, &out, &diag)
				}
				if _, err := os.Lstat(file); !os.IsNotExist(err) {
					t.Fatalf("saved a request without valid %s: %v", field, err)
				}
			}
		})
	}
}
