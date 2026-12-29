package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const listedClusterTemplate = `{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoCluster",
	"metadata":{"name":%q,"namespace":%q,"uid":%q,"resourceVersion":"7","generation":2},
	"spec":{"version":"2.6.4","replicas":3,"paused":%t},
	"status":{"observedGeneration":2,"currentVersion":"2.6.4","readyReplicas":%d,
	"conditions":[{"type":"Available","status":%q,"reason":"Fixture","observedGeneration":2}]}}`

// listServer serves discovery and namespaced or cluster-wide OpenBaoCluster lists. denied rejects every list.
func listServer(t *testing.T, denied bool) *httptest.Server {
	t.Helper()
	prod := fmt.Sprintf(listedClusterTemplate, "prod", "context-namespace", "uid-prod", false, 3, "True")
	stage := fmt.Sprintf(listedClusterTemplate, "stage", "context-namespace", "uid-stage", true, 1, "False")
	other := fmt.Sprintf(listedClusterTemplate, "edge", "other-namespace", "uid-edge", false, 3, "True")
	list := func(items ...string) string {
		return `{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoClusterList","metadata":{"resourceVersion":"9"},"items":[` +
			strings.Join(items, ",") + `]}`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method: %s", r.Method)
		}
		switch r.URL.Path {
		case "/apis/kubebao.org/v1alpha1":
			http.NotFound(w, r)
		case "/apis/openbao.org/v1alpha1":
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"openbao.org/v1alpha1","resources":[
				{"name":"openbaoclusters","kind":"OpenBaoCluster","namespaced":true}]}`)
		case "/apis/openbao.org/v1alpha1/namespaces/context-namespace/openbaoclusters":
			if denied {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"kind":"Status","message":"PRIVATE_LIST_CANARY"}`)
				return
			}
			_, _ = fmt.Fprint(w, list(stage, prod))
		case "/apis/openbao.org/v1alpha1/openbaoclusters":
			_, _ = fmt.Fprint(w, list(stage, other, prod))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestListShowsClustersInTheSelectedNamespace(t *testing.T) {
	t.Parallel()
	server := listServer(t, false)
	var stdout, stderr bytes.Buffer
	if code := direct(
		context.Background(),
		[]string{"list", "--kubeconfig", statusConfig(t, server.URL)},
		&stdout,
		&stderr,
	); code != 0 {
		t.Fatalf("exit %d; stderr %s", code, &stderr)
	}
	text := stdout.String()
	for _, want := range []string{
		"OpenBaoClusters  namespace context-namespace · context fixture",
		"NAME   OPENBAO  VOTERS  AVAILABLE  TEMPLATE",
		"kubebao-cluster status prod -n context-namespace --api-group openbao.org --context fixture --kubeconfig",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Index(text, "prod ") > strings.Index(text, "stage ") || strings.Contains(text, "edge") ||
		strings.Contains(text, "NAMESPACE") {
		t.Fatalf("list is unsorted or leaked another namespace:\n%s", text)
	}
	if !strings.Contains(squeezeText(text), "stage 2.6.4 1/3 False unconfirmed paused") {
		t.Fatalf("paused cluster row:\n%s", text)
	}
}

func TestListAllNamespacesJSON(t *testing.T) {
	t.Parallel()
	server := listServer(t, false)
	var stdout, stderr bytes.Buffer
	args := []string{"ls", "-A", "-o", "json", "--color", "always", "--kubeconfig", statusConfig(t, server.URL)}
	if code := direct(context.Background(), args, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr %s", code, &stderr)
	}
	var report listReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, c := range report.Clusters {
		names = append(names, c.Namespace+"/"+c.Name)
		if c.Observation == nil || c.UID == "" {
			t.Fatalf("cluster without observation or UID: %+v", c)
		}
	}
	if report.SchemaVersion != "v2" || strings.Contains(stdout.String(), "normalizedEvidence") ||
		!report.AllNamespaces || report.Target.Namespace != "" || strings.Join(names, ",") !=
		"context-namespace/prod,context-namespace/stage,other-namespace/edge" ||
		strings.Contains(stdout.String(), "\x1b[") {
		t.Fatalf("all-namespace report: %+v", report)
	}
	if len(report.Clusters[1].Observation.Attention) == 0 {
		t.Fatal("an unavailable, paused cluster has no status attention")
	}
}

func TestListDeniedIsIncompleteWithoutProviderText(t *testing.T) {
	t.Parallel()
	server := listServer(t, true)
	var stdout, stderr bytes.Buffer
	code := direct(context.Background(), []string{"list", "--kubeconfig", statusConfig(t, server.URL)}, &stdout, &stderr)
	if code != 3 || !strings.Contains(stdout.String(), "permission denied") || !strings.Contains(stdout.String(), "-n NAME") ||
		strings.Contains(stdout.String()+stderr.String(), "CANARY") {
		t.Fatalf("denied list: exit %d; stdout %s; stderr %s", code, &stdout, &stderr)
	}
}

func TestStaticFlagAndArgumentCompletion(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("completion read %s", r.URL.Path)
	}))
	defer server.Close()
	config := statusConfig(t, server.URL)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"__complete", "status", "--kubeconfig", config, "--context", ""}, ":4"},
		{[]string{"__complete", "check", "--kubeconfig", config, ""}, ":4"},
		{[]string{"__complete", "status", "--kubeconfig", config, "pr"}, ":4"},
		{[]string{"__complete", "status", "prod", "--kubeconfig", config, ""}, ":4"},
		{[]string{"__complete", "doctor", "--max-backup-age", "1h", "--fail-on", ""}, "info|warning|error|none|:4"},
		{[]string{"__complete", "check", "--wait", "--poll-interval", "1s", "--require", ""}, "available|latest-backup-tested|:4"},
		{[]string{"__complete", "doctor", "--fail-on", ""}, "info|warning|error|none|:4"},
		{[]string{"__complete", "list", "--color", ""}, "auto|always|never|:4"},
		{[]string{"__complete", "check", "--require", ""}, "available|latest-backup-tested|:4"},
	} {
		var stdout, stderr bytes.Buffer
		if code := direct(context.Background(), tc.args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d", tc.args, code)
		}
		if got := strings.Join(strings.Split(strings.TrimSpace(stdout.String()), "\n"), "|"); got != tc.want {
			t.Fatalf("%v completions = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestEveryReportingCommandCompletesOutput(t *testing.T) {
	t.Parallel()
	for _, path := range [][]string{
		{"list"},
		{"status"},
		{"doctor"},
		{"support-bundle"},
		{"check"},
		{"observe"},
	} {
		var stdout, stderr bytes.Buffer
		args := append(append([]string{"__complete"}, path...), "--output", "")
		if code := direct(context.Background(), args, &stdout, &stderr); code != 0 ||
			strings.Join(strings.Split(strings.TrimSpace(stdout.String()), "\n"), "|") != "text|json|:4" {
			t.Fatalf("%v: --output completions = %q", path, &stdout)
		}
	}
}

func TestStandaloneCompletionScripts(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		var stdout, stderr bytes.Buffer
		if code := direct(context.Background(), []string{"completion", shell}, &stdout, &stderr); code != 0 || stdout.Len() == 0 {
			t.Fatalf("%s completion: exit %d; stderr %s", shell, code, &stderr)
		}
	}
}

func squeezeText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

func TestEmptyAndDeniedListsNeverShareTheSameConclusion(t *testing.T) {
	t.Parallel()
	for _, denied := range []bool{false, true} {
		backend := listServer(t, denied)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !denied && strings.HasSuffix(r.URL.Path, "/openbaoclusters") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(
					w,
					`{"kind":"OpenBaoClusterList","apiVersion":"openbao.org/v1alpha1","metadata":{"resourceVersion":"1"},"items":[]}`,
				)
				return
			}
			backend.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		var out, errOut bytes.Buffer
		args := []string{"list", "--kubeconfig", statusConfig(t, server.URL)}
		code := hosted(t.Context(), "kubectl-kubebao", args, &out, &errOut)
		text := out.String()
		if denied {
			if code != 3 || strings.Contains(text, "No OpenBaoClusters") || !strings.Contains(text, "permission denied") {
				t.Fatalf("denied list returned %d: %s", code, text)
			}
		} else if code != 0 || !strings.Contains(text, "No OpenBaoClusters") ||
			!strings.Contains(text, "kubectl kubebao cluster list -A --api-group openbao.org --context fixture --kubeconfig") {
			t.Fatalf("empty list returned %d: %s", code, text)
		}
	}
}

func TestListMissingSelectedAPIGroup(t *testing.T) {
	t.Parallel()
	api := listServer(t, false)
	var out, diag bytes.Buffer
	args := []string{"list", "--api-group", "kubebao.org", "--kubeconfig", statusConfig(t, api.URL)}
	if code := direct(
		t.Context(),
		args,
		&out,
		&diag,
	); code != 1 || !strings.Contains(out.String(), "kubebao.org") ||
		strings.Contains(out.String(), "openbao.org") {
		t.Fatalf("expected a conclusion about the selected group only: %d %s %s", code, &out, &diag)
	}
}

// Only admitted pages contribute rows: one invalid item rejects its whole page, and the list stays incomplete.
func TestPartialListKeepsAdmittedPagesOnly(t *testing.T) {
	t.Parallel()
	backend := listServer(t, false)
	first := fmt.Sprintf(listedClusterTemplate, "prod", "context-namespace", "uid-prod", false, 0, "True")
	valid := fmt.Sprintf(listedClusterTemplate, "stage", "context-namespace", "uid-stage", false, 3, "True")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/openbaoclusters") {
			backend.Config.Handler.ServeHTTP(w, r)
			return
		}
		next, items := `,"continue":"next"`, first
		if r.URL.Query().Get("continue") != "" {
			next, items = "", valid+`,{"metadata":{"name":"broken","namespace":"elsewhere","uid":"uid-broken"}}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"kind":"OpenBaoClusterList","apiVersion":"openbao.org/v1alpha1",
			"metadata":{"resourceVersion":"9"%s},"items":[%s]}`, next, items)
	}))
	defer server.Close()
	args := []string{"list", "--kubeconfig", statusConfig(t, server.URL)}
	var out, diagnostics bytes.Buffer
	code := direct(t.Context(), append(args, "-o", "json"), &out, &diagnostics)
	report := decodeReport[listReport](t, out.String(), "cluster list", 3)
	if code != 3 || len(report.Clusters) != 1 || report.Clusters[0].Name != "prod" || strings.Contains(out.String(), "stage") {
		t.Fatalf("partial list: exit %d: %s", code, &out)
	}
	if voters := report.Clusters[0].Observation.Voters; voters.Ready.Value == nil || *voters.Ready.Value != 0 {
		t.Fatal("a reported zero became missing")
	}
	out.Reset()
	if code := direct(t.Context(), args, &out, &diagnostics); code != 3 || !strings.Contains(out.String(), "prod") ||
		strings.Contains(out.String(), "stage") || !strings.Contains(out.String(), "Incomplete list") {
		t.Fatalf("partial list text: exit %d: %s", code, &out)
	}
}
