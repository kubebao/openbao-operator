package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubebao/openbao-operator-cli/clikit"

	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

var controlCommands = []string{"pause", "resume", "maintenance enable", "maintenance disable", "restart"}

func TestControlFlagsMustFollowTheAction(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer api.Close()
	cfg := statusConfig(t, api.URL)
	identity := []string{"--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", "kubebao.org"}
	standalone := clikit.Invocation{Mode: clikit.Run, Extension: "cluster"}
	for _, args := range [][]string{
		{"--submit", "--request-file", "resume", "pause", "prod"},
		{"--submit", "--request-file", "pause", "resume", "prod"},
		{"--dry-run", "pause", "restart"},
		{"--request-file", "resume", "pause", "prod", "--submit"},
		{"--submit=true", "restart", "prod", "--request-file", "pause"},
		{"--wait", "--request-file", "pause", "resume", "prod", "--submit"},
		{"maintenance", "--submit", "--request-file", "disable", "enable", "prod"},
		{"maintenance", "--submit", "--request-file", "enable", "disable", "prod"},
		{"maintenance", "--dry-run", "enable", "disable"},
		{"--request-file", "pause", "maintenance", "enable", "prod", "--submit"},
		{"--dry-run=true", "maintenance", "disable", "prod"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			assertLocalRejection(t, standalone, slices.Concat(args, identity))
			assertLocalRejection(t, standalone, slices.Concat([]string{"--color", "never"}, args, identity))
			assertLocalRejection(t, targetInvocation("kubebao", "kubebao.org"), append(slices.Clone(args), "--kubeconfig", cfg))
		})
	}
	assertLocalRejection(t, standalone, slices.Concat(
		[]string{"maintenance", "--color", "never", "--submit", "--request-file", "disable", "enable", "prod"}, identity,
	))
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || requests.Load() != 0 {
		t.Fatalf("misplaced flags reached %d requests or created files %v: %v", requests.Load(), files, err)
	}
}

func TestControlAcceptsCommandNamesAfterTheAction(t *testing.T) {
	t.Chdir(t.TempDir())
	fixture := &controlFixture{}
	api := fixture.server(t, true)
	cfg := statusConfig(t, api.URL)
	args := []string{
		"--color", "never", "pause", "prod", "--submit", "--request-file", "resume",
		"--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", fixture.group,
	}
	var out, diag bytes.Buffer
	if code := direct(t.Context(), args, &out, &diag); code != 0 || fixture.patches.Load() != 1 {
		t.Fatalf("command-shaped filename changed the action: %d %s %s", code, &out, &diag)
	}
	paused, _, _ := fixture.state()
	if _, err := control.ReadRequest(t.Context(), "resume"); err != nil || !paused {
		t.Fatalf("pause did not save its request under the selected filename: %v", err)
	}
}

func TestControlModesRejectBeforeAccess(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	cfg := statusConfig(t, server.URL)
	t.Setenv("KUBECONFIG", cfg)
	path := filepath.Join(t.TempDir(), "request.json")
	inv := targetInvocation("kubebao", "kubebao.org")
	for _, name := range controlCommands {
		cmd := strings.Fields(name)
		base := slices.Concat(cmd, []string{"--kubeconfig", cfg})
		for _, flags := range [][]string{
			{},
			{"--dry-run=false"},
			{"--submit=false", "--request-file", path},
			{"--submit=false", "--dry-run"},
			{"--dry-run=false", "--submit", "--request-file", path},
			{"--dry-run", "--submit", "--request-file", path},
			{"--submit"},
			{"--request-file", path},
			{"--dry-run", "--wait"},
			{"--dry-run", "--wait=false"},
			{"--dry-run", "--request-file", path},
			{"--dry-run", "--wait-timeout", "1s"},
			{"--dry-run", "--poll-interval", "1s"},
			{"--dry-run", "--dry-run"},
			{"--dry-run", "--dry-run=false"},
			{"--dry-run=false", "--dry-run"},
			{"--submit", "--submit", "--request-file", path},
			{"--submit=false", "--submit", "--request-file", path},
			{"--submit", "--submit=false", "--request-file", path},
			{"--submit", "--request-file", path, "--request-file", path},
			{"--submit", "--request-file", path, "--wait", "--wait=false"},
			{"--submit", "--request-file", path, "--wait=false"},
			{"--submit", "--request-file", path, "--wait", "--wait"},
			{"--submit", "--request-file", path, "--help=false"},
			{"--submit", "--request-file", path, "-h", "--help=false"},
			{"--submit", "--request-file", path, "--help=false", "-h"},
			{"--submit", "--request-file=", "--wait"},
			{"--submit", "--request-file", "--dry-run"},
			{"--submit", "--request-file", path, "--wait", "--wait-timeout", "0s"},
			{"--submit", "--request-file", path, "--wait", "--poll-interval", "1ms"},
			{"--dry-run", "-n", "context-namespace", "--namespace", "context-namespace"},
			{"--dry-run", "--context", "alternate", "--context", "alternate"},
			{"--dry-run", "--api-group", "kubebao.org", "--api-group", "kubebao.org"},
			{"--dry-run", "--kubeconfig", cfg},
			{"--dry-run", "--request-timeout", "0s"},
			{"--dry-run", "-o", "json", "--output", "text"},
			{"--dry-run", "prod", "prod"},
			{"--dry-run", ""},
			{"--dry-run", "--submit=PRIVATE_CANARY"},
		} {
			assertLocalRejection(t, inv, slices.Concat(base, flags))
		}
		testControlIdentity(t, cmd, cfg, path)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) || requests.Load() != 0 {
		t.Fatalf("rejected controls opened the request file or sent %d requests", requests.Load())
	}
}

func testControlIdentity(t *testing.T, cmd []string, cfg, path string) {
	t.Helper()
	directInv := clikit.Invocation{Mode: clikit.Run, Extension: "cluster"}
	for _, mode := range [][]string{
		{"--submit", "false", "--request-file", path},
		{"--submit", "--request-file", path, "--wait", "false"},
		{"--dry-run", "false"},
	} {
		identity := []string{"--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", "kubebao.org"}
		assertLocalRejection(t, directInv, slices.Concat(cmd, mode, identity))
	}
	for _, mode := range [][]string{{"--dry-run"}, {"--submit", "--request-file", path}} {
		full := []string{"prod", "--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", "kubebao.org"}
		for _, remove := range [][2]int{{0, 1}, {1, 3}, {3, 5}, {5, 7}, {7, 9}} {
			assertLocalRejection(t, directInv, slices.Concat(cmd, full[:remove[0]], full[remove[1]:], mode))
		}
		for _, entry := range []string{"kubebao", "kubectl"} {
			inv := targetInvocation(entry, "kubebao.org")
			for _, conflict := range [][]string{
				{"other"},
				{"--namespace", "other"},
				{"--context", "fixture"},
				{"--api-group", "openbao.org"},
				{"prod", "-n", "other"},
				{"prod", "--context", "fixture"},
				{"prod", "--api-group", "openbao.org"},
			} {
				assertLocalRejection(t, inv, slices.Concat(cmd, conflict, mode, []string{"--kubeconfig", cfg}))
			}
			assertLocalRejection(t, inv, slices.Concat(cmd, mode))
			inv.Target = nil
			assertLocalRejection(t, inv, slices.Concat(cmd, full, mode))
		}
	}
}

func TestControlCanDisambiguateLiteralNames(t *testing.T) {
	t.Parallel()
	var reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/kubebao.org/v1alpha1" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
		}
		reads.Add(1)
		http.NotFound(w, r)
	}))
	defer api.Close()
	flags := []string{
		"--dry-run",
		"--kubeconfig",
		statusConfig(t, api.URL),
		"--context",
		"fixture",
		"-n",
		"team",
		"--api-group",
		"kubebao.org",
		"-o",
		"json",
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"false", slices.Concat([]string{"pause", "false"}, flags)},
		{"false", slices.Concat([]string{"pause"}, flags, []string{"--", "false"})},
		{"resume", slices.Concat([]string{"--color", "never", "pause", "resume"}, flags)},
		{"disable", slices.Concat([]string{"maintenance", "--color=never", "enable", "disable"}, flags)},
	} {
		var out, diag bytes.Buffer
		code := direct(t.Context(), tc.args, &out, &diag)
		var report control.Report
		if code != 1 || json.Unmarshal(out.Bytes(), &report) != nil || report.Target.Name != tc.name || report.ResultCode != "not_found" ||
			reads.Swap(0) != 1 {
			t.Errorf("literal name was misparsed: %d %s %s", code, &out, &diag)
		}
	}
}

func controlAPI(t *testing.T, name, group string, lost bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	if name == "restart" {
		f := &restartFixture{group: group, unknown: lost}
		return f.server(t, true), &f.patches
	}
	f := &controlFixture{group: group, unknown: lost, paused: name == "resume", maintenance: name == "maintenance disable"}
	return f.server(t, true), &f.patches
}

func TestHostedControlUsesOnlySelectedTarget(t *testing.T) {
	t.Parallel()
	for _, name := range controlCommands {
		for _, entry := range []string{"kubebao", "kubectl"} {
			for _, group := range []string{"kubebao.org", "openbao.org"} {
				t.Run(entry+"/"+group+"/"+name, func(t *testing.T) {
					inv := targetInvocation(entry, group)
					for _, repeat := range []bool{false, true} {
						testHostedControl(t, inv, name, group, repeat)
					}
				})
			}
		}
	}
}

func testHostedControl(t *testing.T, inv clikit.Invocation, name, group string, repeat bool) {
	t.Helper()
	api, patches := controlAPI(t, name, group, false)
	cfg := statusConfig(t, api.URL)
	path := filepath.Join(t.TempDir(), "original request.json")
	args := append(strings.Fields(name), "--kubeconfig", cfg, "-o", "json")
	if repeat {
		args = append(args, "prod", "--context", "alternate", "--namespace", "context-namespace", "--api-group", group)
	}
	for i, mode := range [][]string{{"--dry-run=true"}, {"--submit=true", "--request-file", path, "--wait"}} {
		var out, diag bytes.Buffer
		code := Execute(t.Context(), inv, slices.Concat(args, mode), &out, &diag)
		var result struct {
			Command    string
			Target     evidence.Target
			ResultCode string
			Submission *control.Result
		}
		if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || result.Target.DeclaredTarget != "payments-prod" ||
			result.Target.Context != "alternate" || result.Target.Name != "prod" || result.Target.Namespace != "context-namespace" ||
			result.Target.APIGroup != group || result.Target.UID != "cluster" || result.Command != "cluster "+name ||
			result.Submission == nil || result.Submission.Requests != 1 || patches.Load() != int32(i+1) ||
			strings.Contains(out.String(), cfg) || strings.Contains(out.String(), path) {
			t.Fatalf("mode %v: exit %d %s %s", mode, code, &out, &diag)
		}
		if i == 0 {
			if _, err := os.Lstat(path); !os.IsNotExist(err) || result.Submission.Outcome != control.OutcomeDryRunAccepted ||
				result.ResultCode != "dry_run_accepted" {
				t.Fatalf("dry run wrote a plan or reported acceptance: %s", &out)
			}
		} else if result.ResultCode != "observed" || result.Submission.Outcome != control.OutcomeAccepted {
			t.Fatalf("expected separate submission and observation: %s", &out)
		}
	}
	privateRequestContents(t, path, cfg, api.URL)
}

func TestControlHelpAndCompletionAreOffline(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"", "kubebao", "kubectl"} {
		inv := targetInvocation(entry, "kubebao.org")
		prefix := "kubebao --target payments-prod cluster"
		switch entry {
		case "":
			inv.Target = nil
			prefix = "kubebao-cluster"
		case "kubectl":
			prefix = "kubectl " + prefix
		}
		for _, name := range controlCommands {
			inv.Mode = clikit.Help
			var out, diag bytes.Buffer
			code := Execute(t.Context(), inv, strings.Fields(name), &out, &diag)
			if code != 0 || !strings.Contains(out.String(), prefix+" "+name+" ") || !strings.Contains(out.String(), "--dry-run") ||
				!strings.Contains(out.String(), "--submit --request-file") || !strings.Contains(out.String(), "--kubeconfig FILE") {
				t.Fatalf("help %s: exit %d %s %s", name, code, &out, &diag)
			}
			inv.Mode = clikit.Complete
			out.Reset()
			args := append(
				strings.Fields(name),
				"--kubeconfig",
				"/missing/config",
				"--submit",
				"--request-file",
				"/missing/plan",
				"--output",
				"",
			)
			if code := Execute(t.Context(), inv, args, &out, &diag); code != 0 || out.String() != "text\njson\n:4\n" {
				t.Fatalf("completion %s: exit %d %s %s", name, code, &out, &diag)
			}
			out.Reset()
			args = append(strings.Fields(name), "--dry-run", "--")
			if code := Execute(t.Context(), inv, args, &out, &diag); code != 0 || !strings.Contains(out.String(), "--context") ||
				strings.Contains(out.String(), "--submit") || strings.Contains(out.String(), "--wait") ||
				strings.Contains(out.String(), "--poll-interval") || strings.Contains(out.String(), "--request-file") {
				t.Fatalf("dry run completion %s: exit %d %s %s", name, code, &out, &diag)
			}
		}
	}
}
