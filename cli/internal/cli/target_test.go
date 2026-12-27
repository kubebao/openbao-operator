package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubebao/openbao-operator-cli/clikit"

	"github.com/kubebao/openbao-operator/cli/internal/bundle"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

func targetInvocation(entry, group string) clikit.Invocation {
	return clikit.Invocation{
		Mode: clikit.Run, Entry: entry, Extension: "cluster", Protocol: clikit.Protocol, Display: clikit.Display{Color: "auto"},
		Target: &clikit.Target{
			Name:           "payments-prod",
			Selection:      "explicit",
			BindingVersion: 1,
			Binding: json.RawMessage(
				fmt.Sprintf(`{"context":"alternate","namespace":"context-namespace","name":"prod","apiGroup":%q}`, group),
			),
		},
	}
}

// Neither the current context nor the alternate context's default namespace
// matches this selection. The fixture refuses every request outside it.
func TestTargetSelectionAndReadScope(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"kubebao.org", "openbao.org"} {
		t.Run(group, func(t *testing.T) {
			testGroupSelection(t, group)
		})
	}
}

func testGroupSelection(t *testing.T, group string) {
	t.Helper()
	var backend *httptest.Server
	if group == "kubebao.org" {
		backend = nativeDoctorServer(t)
	} else {
		backend = doctorServer(t, true, false)
	}
	var clusters, related, discovery atomic.Int32
	prefix := "/apis/" + group + "/v1alpha1"
	target := prefix + "/namespaces/context-namespace/openbaoclusters/prod"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case prefix:
			discovery.Add(1)
		case target:
			clusters.Add(1)
		case prefix + "/namespaces/context-namespace/openbaorestores",
			"/apis/apps/v1/namespaces/context-namespace/statefulsets", "/api/v1/namespaces/context-namespace/pods":
			related.Add(1)
		default:
			t.Errorf("unexpected scope %s", r.URL.Path)
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	defer api.Close()
	config := statusConfig(t, api.URL)
	for _, entry := range []string{"kubebao", "kubectl"} {
		inv := targetInvocation(entry, group)
		file := filepath.Join(t.TempDir(), "evidence.tar.gz")
		for _, args := range [][]string{
			{"status"},
			{"status", "prod", "--context", "alternate", "-n", "context-namespace", "--api-group", group},
			{"check", "--require", "available", "--wait"},
			{"doctor"},
			{"support-bundle", "--output-file", file},
		} {
			assertBoundReport(t, inv, group, config, args)
			wide := args[0] == "doctor" || args[0] == "support-bundle"
			wantCluster, wantRelated := int32(1), int32(0)
			if wide {
				wantCluster, wantRelated = 2, 3
			}
			if discovery.Swap(0) != 1 || clusters.Swap(0) != wantCluster || related.Swap(0) != wantRelated {
				t.Fatalf("unexpected reads for %s with %s", args[0], entry)
			}
		}
		saved, err := bundle.Read(t.Context(), file)
		if err != nil || saved.Manifest.Target.DeclaredTarget != "" || saved.Manifest.Target.Selection != nil {
			t.Fatalf("local association persisted in bundle: %v", err)
		}
		var out, diagnostics bytes.Buffer
		inv.Target = nil
		if code := Execute(
			t.Context(),
			inv,
			[]string{"doctor", "--bundle", file, "-o", "json"},
			&out,
			&diagnostics,
		); code != 0 || !json.Valid(out.Bytes()) ||
			strings.Contains(out.String(), "payments-prod") ||
			discovery.Load()+clusters.Load()+related.Load() != 0 {
			t.Fatalf("offline replay: exit %d %s %s", code, &out, &diagnostics)
		}
	}
}

func assertBoundReport(t *testing.T, inv clikit.Invocation, group, config string, args []string) {
	t.Helper()
	var out, diagnostics bytes.Buffer
	code := Execute(t.Context(), inv, append(args, "--kubeconfig", config, "-o", "json"), &out, &diagnostics)
	var report struct {
		Command string
		Target  evidence.Target
	}
	if code != 0 || json.Unmarshal(out.Bytes(), &report) != nil || strings.Count(out.String(), "\n") != 1 ||
		report.Command != "cluster "+args[0] || report.Target.DeclaredTarget != "payments-prod" ||
		report.Target.Name != "prod" || report.Target.Namespace != "context-namespace" ||
		report.Target.Context != "alternate" ||
		report.Target.APIGroup != group || report.Target.UID != "cluster" || strings.Contains(out.String(), config) {
		t.Fatalf("%s %s: exit %d %s %s", inv.Entry, args[0], code, &out, &diagnostics)
	}
}

func TestNamedObservationMatchesSavedRequestBeforeCredentials(t *testing.T) {
	t.Parallel()
	f := &controlFixture{}
	server := f.serve(t)
	cfg, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
	f.save(t, cfg, file, "pause")
	inv := targetInvocation("kubectl", f.group)
	args := []string{"observe", "--request-file", file, "-o", "json"}
	var out, diagnostics bytes.Buffer
	code := Execute(t.Context(), inv, append(args, "--kubeconfig", cfg), &out, &diagnostics)
	var report struct {
		Command  string
		ReadOnly bool
		Target   evidence.Target
	}
	if code != 0 || json.Unmarshal(out.Bytes(), &report) != nil || !report.ReadOnly || report.Command != "cluster observe" ||
		report.Target.DeclaredTarget != "payments-prod" || report.Target.Context != "alternate" || report.Target.UID != "cluster" {
		t.Fatalf("observe: exit %d %s %s", code, &out, &diagnostics)
	}
	for _, wrong := range []string{"prod", "context-namespace", "kubebao.org"} {
		bad := targetInvocation("kubebao", f.group)
		value := "other"
		if wrong == "kubebao.org" {
			value = "openbao.org"
		}
		bad.Target.Binding = bytes.Replace(bad.Target.Binding, []byte(wrong), []byte(value), 1)
		assertLocalRejection(t, bad, append(args, "--kubeconfig", "/missing/config"))
	}
}

func assertLocalRejection(t *testing.T, inv clikit.Invocation, args []string) {
	t.Helper()
	var out, diagnostics bytes.Buffer
	code := Execute(t.Context(), inv, args, &out, &diagnostics)
	if code != 1 || out.Len() != 0 || diagnostics.Len() == 0 || strings.Contains(diagnostics.String(), "cannot load kubeconfig") ||
		strings.Contains(diagnostics.String(), "PRIVATE_CANARY") {
		t.Fatalf("scope error opened credentials or leaked input: %q, exit %d, %s %s", args, code, &out, &diagnostics)
	}
}

func TestTargetConflictPrecedesLocalFiles(t *testing.T) {
	t.Parallel()
	inv := targetInvocation("kubebao", "kubebao.org")
	for _, args := range [][]string{
		{"support-bundle", "other", "--output-file", t.TempDir()},
		{"support-bundle", "--context", "wrong", "--output-file", t.TempDir()},
		{"observe", "--context", "wrong", "--request-file", t.TempDir()},
		{"observe", "--namespace", "other", "--request-file", t.TempDir()},
		{"observe", "--api-group", "openbao.org", "--request-file", t.TempDir()},
		{"restart", "other", "--submit", "--request-file", t.TempDir()},
		{"pause", "--context", "wrong", "--submit", "--request-file", t.TempDir()},
		{"maintenance", "enable", "prod", "-n", "other", "--submit", "--request-file", t.TempDir()},
	} {
		var out, diag bytes.Buffer
		code := Execute(t.Context(), inv, args, &out, &diag)
		if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "must match the selected target") {
			t.Errorf("%s checked a file before the target: %d %s", args[0], code, &diag)
		}
	}
}

func TestNoFallbackOrWiderSelection(t *testing.T) {
	t.Parallel()
	inv := targetInvocation("kubebao", "kubebao.org")
	for _, args := range [][]string{
		{"status", "other"},
		{"check", "other", "--require", "available"},
		{"doctor", "other"},
		{"support-bundle", "other", "--output-file", filepath.Join(t.TempDir(), "bundle")},
		{"status", "--context", "fixture"},
		{"status", "-n", "other"},
		{"status", "--api-group", "openbao.org"},
		{"status", "--context", ""},
		{"status", ""},
		{"status", "--context", "alternate", "--context", "alternate"},
		{"list"},
		{"ls", "-A"},
		{"list", "--namespace", "context-namespace"},
		{"doctor", "--bundle", "/missing/bundle"},
		{"status", "-n", "context-namespace", "--namespace", "other"},
		{"status", "--output", "json", "-o", "json"},
		{"status", "--watch", "--watch=false"},
		{"doctor", "--max-backup-age", "1h", "--max-backup-age", "1h"},
		{"check", "--require", "available", "--wait", "--wait"},
		{"check", "--require", "available", "--require", "available"},
		{"status", "--request-timeout", "PRIVATE_CANARY"},
		{"status", "--watch=PRIVATE_CANARY"},
		{"observe", "--submit"},
		{"restart", "prod"},
		{"pause", "prod"},
		{"resume", "prod"},
		{"maintenance", "enable", "prod"},
	} {
		assertLocalRejection(t, inv, append(args, "--kubeconfig", "/missing/config"))
	}
	for _, bad := range []string{
		`{}`, `null`, `{"context":"fixture","namespace":"ns","name":"prod"}`,
		`{"context":"fixture","namespace":"ns","name":"prod","apiGroup":"unknown"}`,
		`{"context":"fixture","namespace":"ns","name":"prod","apigroup":"kubebao.org"}`,
		`{"context":"fixture","namespace":"ns","name":"prod","apiGroup":"kubebao.org","extra":"PRIVATE_CANARY"}`,
		`{"context":"token=PRIVATE_CANARY","namespace":"ns","name":"prod","apiGroup":"kubebao.org"}`,
		`{"context":"fixture","namespace":"ns","name":"P!","apiGroup":"kubebao.org"}`,
		`{"context":"fixture","namespace":"a.b","name":"prod","apiGroup":"kubebao.org"}`,
	} {
		inv.Target.Binding = json.RawMessage(bad)
		assertLocalRejection(t, inv, []string{"status", "--kubeconfig", "/missing/config"})
	}
}

func TestHostedReadsRequireKubeconfigAndNeverDiscoverAnotherGroup(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/kubebao.org/v1alpha1" {
			t.Errorf("unexpected read %s %s", r.Method, r.URL.Path)
		}
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer api.Close()
	config := statusConfig(t, api.URL)
	t.Setenv("KUBECONFIG", config)
	inv := targetInvocation("kubebao", "kubebao.org")
	for _, args := range [][]string{
		{"status"},
		{"check", "--require", "available"},
		{"doctor"},
		{"support-bundle", "--output-file", filepath.Join(t.TempDir(), "bundle")},
	} {
		var out, diagnostics bytes.Buffer
		if code := Execute(
			t.Context(),
			inv,
			args,
			&out,
			&diagnostics,
		); code != 1 || out.Len() != 0 ||
			!strings.Contains(diagnostics.String(), "--kubeconfig FILE") {
			t.Fatalf("hosted %s used ambient credentials: %s %s", args[0], &out, &diagnostics)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("hosted read consulted the current context")
	}
	var out, diagnostics bytes.Buffer
	if code := Execute(
		t.Context(),
		inv,
		[]string{"status", "--kubeconfig", config, "-o", "json"},
		&out,
		&diagnostics,
	); code != 1 || calls.Load() != 1 ||
		!strings.Contains(out.String(), `"resultCode":"not_found"`) {
		t.Fatalf("unexpected API group fallback: %s %s", &out, &diagnostics)
	}
}
