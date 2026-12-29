package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
)

func doctorServer(t *testing.T, ready bool, denied bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation: %s", r.Method)
		}
		switch r.URL.Path {
		case "/apis/kubebao.org/v1alpha1":
			http.NotFound(w, r)
		case "/apis/openbao.org/v1alpha1":
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"openbao.org/v1alpha1","resources":[
			{"name":"openbaoclusters","kind":"OpenBaoCluster","namespaced":true}]}`)
		case "/apis/openbao.org/v1alpha1/namespaces/context-namespace/openbaoclusters/prod":
			_, _ = fmt.Fprint(w, `{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoCluster",
			"metadata":{"name":"prod","namespace":"context-namespace","uid":"cluster","generation":1,"resourceVersion":"10"},
			"spec":{"replicas":1},"status":{"observedGeneration":1,"workload":{},"adminOps":{},"conditions":[
			{"type":"Available","status":"True","observedGeneration":1},
			{"type":"OpenBaoSealed","status":"False","observedGeneration":1}]}}`)
		case "/apis/apps/v1/namespaces/context-namespace/statefulsets":
			_, _ = fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"StatefulSetList","metadata":{"resourceVersion":"100"},"items":[
			{"metadata":{"name":"prod","namespace":"context-namespace","uid":"set","generation":1,
			"ownerReferences":[{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoCluster",
			"name":"prod","uid":"cluster","controller":true}]},
			"spec":{"replicas":1},"status":{"observedGeneration":1,"readyReplicas":1}}]}`)
		case "/api/v1/namespaces/context-namespace/pods":
			if denied {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"kind":"Status","message":"API_PRIVATE_CANARY"}`)
				return
			}
			condition := "False"
			if ready {
				condition = "True"
			}
			_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"100"},"items":[
			{"metadata":{"name":"prod-0","namespace":"context-namespace","uid":"pod","generation":1,
			"ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"prod","uid":"set","controller":true}]},
			"spec":{"containers":[{"args":["SPEC_PRIVATE_CANARY"]}]},"status":{"phase":"Running","conditions":[
			{"type":"Ready","observedGeneration":1,"status":%q,"reason":"FixtureReadiness"}]}}]}`, condition)
		case "/apis/openbao.org/v1alpha1/namespaces/context-namespace/openbaorestores":
			_, _ = fmt.Fprint(
				w,
				`{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoRestoreList","metadata":{"resourceVersion":"100"},"items":[]}`,
			)
		default:
			t.Errorf("unexpected read: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDoctorCommandResults(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		ready, denied bool
		threshold     string
		code          int
	}{
		{"captured readiness", true, false, "warning", 0},
		{"readiness finding", false, false, "warning", 2},
		{"lower threshold", false, false, "info", 2},
		{"disabled threshold", false, false, "none", 0},
		{"higher threshold", false, false, "error", 0},
		{"incomplete evidence", true, true, "none", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := doctorServer(t, tc.ready, tc.denied)
			var stdout, stderr bytes.Buffer
			code := direct(context.Background(), []string{
				"doctor", "prod", "--kubeconfig", statusConfig(t, server.URL),
				"--api-group", "openbao.org", "--fail-on", tc.threshold, "-o", "json",
			}, &stdout, &stderr)
			var report diagnosticReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("invalid JSON: %v; stderr %s", err, &stderr)
			}
			if code != tc.code || report.ExitCode != tc.code || report.SchemaVersion != "v2" {
				t.Fatalf("unexpected report: code %d, %+v", code, report)
			}
			if report.Evidence.Target.UID != "cluster" || report.Evidence.NormalizedEvidence == nil ||
				len(report.Evidence.NormalizedEvidence.Clusters) != 1 ||
				len(report.Evidence.NormalizedEvidence.Clusters[0].StatefulSets.Observations) != 1 ||
				len(report.Evidence.Associations) == 0 {
				t.Fatal("capture evidence was lost")
			}
			if strings.Contains(stdout.String()+stderr.String(), "PRIVATE_CANARY") {
				t.Fatal("unapproved data reached command output")
			}
		})
	}
}

func TestDoctorVerboseOutputAndWriteFailure(t *testing.T) {
	t.Parallel()
	server := doctorServer(t, false, false)
	args := []string{"doctor", "prod", "--kubeconfig", statusConfig(t, server.URL), "--api-group", "openbao.org", "--verbose"}
	var stdout, stderr bytes.Buffer
	if code := direct(context.Background(), args, &stdout, &stderr); code != 2 || !strings.Contains(stdout.String(), "KBAO-POD-001") ||
		!strings.Contains(stdout.String(), "uid pod") || !strings.Contains(stdout.String(), "Rule coverage") ||
		!strings.Contains(stdout.String(), "╰── Pod prod-0  Running · not ready (FixtureReadiness)") {
		t.Fatalf("verbose finding output failed: code %d; stdout %s", code, &stdout)
	}
	stderr.Reset()
	if code := direct(context.Background(), args, failingWriter{}, &stderr); code != 1 {
		t.Fatalf("output failure returned %d", code)
	}
}

func TestDoctorRejectsThresholdBeforeLoadingCredentials(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := direct(
		context.Background(),
		[]string{"doctor", "prod", "--kubeconfig", "/does/not/exist", "--fail-on", "major"},
		&stdout,
		&stderr,
	)
	if code != 1 || stdout.Len() != 0 || strings.Contains(stderr.String(), "cannot load kubeconfig") {
		t.Fatalf("invalid threshold reached collection: %d %s", code, &stderr)
	}
}

func deniedListConfig(t *testing.T, ready bool, resource string) string {
	t.Helper()
	server := doctorServer(t, ready, false)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		if strings.HasSuffix(r.URL.Path, "/"+resource) {
			http.Error(w, "PRIVATE_CANARY", http.StatusForbidden)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	return statusConfig(t, proxy.URL)
}

func TestDoctorIncompleteEvaluationPrecedesConfirmedFindings(t *testing.T) {
	t.Parallel()
	cfg := deniedListConfig(t, false, "openbaorestores")
	var stdout, stderr bytes.Buffer
	code := direct(
		context.Background(),
		[]string{"doctor", "prod", "--kubeconfig", cfg, "--fail-on", "none", "-o", "json"},
		&stdout,
		&stderr,
	)
	var report diagnosticReport
	if json.Unmarshal(stdout.Bytes(), &report) != nil {
		t.Fatal("diagnostic JSON missing")
	}
	if code != 3 || report.ExitCode != 3 || len(report.Findings) != 1 || report.Findings[0].RuleID != "KBAO-POD-001" {
		t.Fatalf("incomplete diagnosis lost confirmed finding: %d %+v", code, report)
	}
	data, err := json.Marshal(report.Evidence.NormalizedEvidence)
	if err != nil || strings.Contains(string(data), `"exitCode":3`) {
		t.Fatal("process code entered canonical evidence")
	}
}

func TestDeniedChildrenDoNotChangeClusterAvailability(t *testing.T) {
	t.Parallel()
	server := doctorServer(t, true, true)
	cfg := statusConfig(t, server.URL)
	for _, exe := range []string{"kubebao", "kubectl-kubebao"} {
		for _, tc := range []struct {
			verb string
			exit int
			want string
		}{
			{"status", 0, "Available"},
			{"doctor", 3, "Diagnosis incomplete"},
			{"check", 0, "Satisfied · available"},
		} {
			args := []string{tc.verb, "prod", "--kubeconfig", cfg, "--api-group", "openbao.org"}
			if tc.verb == "check" {
				args = append(args, "--require", "available")
			}
			var out, stderr bytes.Buffer
			code := hosted(t.Context(), exe, args, &out, &stderr)
			text := out.String()
			if code != tc.exit || !strings.Contains(text, tc.want) || strings.Contains(text+stderr.String(), "PRIVATE_CANARY") {
				t.Fatalf("%s %s: exit %d: %s %s", exe, tc.verb, code, text, &stderr)
			}
			if tc.verb == "doctor" && (!strings.Contains(text, "pods · permission denied") || strings.Contains(text, "No problems found")) {
				t.Fatal(text)
			}
			if tc.verb == "check" && strings.Contains(text, "cluster status") {
				t.Fatal(text)
			}
		}
	}
}

func TestDeniedStatefulSetsLeadDiagnosis(t *testing.T) {
	t.Parallel()
	cfg := deniedListConfig(t, true, "statefulsets")
	for _, exe := range []string{"kubebao", "kubectl-kubebao"} {
		for _, format := range []string{"text", "json"} {
			var out, stderr bytes.Buffer
			args := []string{
				"doctor",
				"prod",
				"--api-group",
				"openbao.org",
				"--fail-on",
				"none",
				"--kubeconfig",
				cfg,
				"-o",
				format,
			}
			code := hosted(t.Context(), exe, args, &out, &stderr)
			text := out.String()
			if code != 3 || strings.Contains(text+stderr.String(), "PRIVATE_CANARY") {
				t.Fatalf("%s %s exit %d or private content", exe, format, code)
			}
			if format == "text" {
				if !strings.HasPrefix(text, "? Diagnosis incomplete") || !strings.Contains(text, "statefulsets · permission denied") ||
					strings.Contains(text, "no owned") || strings.Contains(text, "No issues found") {
					t.Fatal(text)
				}
				continue
			}
			var r diagnosticReport
			if json.Unmarshal(out.Bytes(), &r) != nil || r.SchemaVersion != "v2" || r.ExitCode != 3 || r.Evidence.Target.UID != "cluster" {
				t.Fatal("invalid diagnostic report")
			}
			lists := map[string]string{}
			for _, step := range r.Evidence.Collection {
				if step.Action == "list" {
					lists[step.Resource] = step.Outcome
				}
			}
			if lists["statefulsets"] != "denied" || lists["pods"] != "collected" || lists["openbaorestores"] != "collected" {
				t.Fatalf("denied and empty lists conflated: %v", lists)
			}
		}
	}
}
