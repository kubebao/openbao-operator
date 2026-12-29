package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/bundle"
)

// Native API fixtures retain the operator's legacy workload metadata keys.
func nativeDoctorServer(t *testing.T) *httptest.Server {
	t.Helper()
	return nativeDoctorServerWithStatus(t, "")
}

func nativeDoctorServerWithStatus(t *testing.T, status string) *httptest.Server {
	t.Helper()
	backend := doctorServer(t, true, false)
	t.Cleanup(backend.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/apis/openbao.org/") {
			http.NotFound(w, r)
			return
		}
		request := r.Clone(r.Context())
		request.URL.Path = strings.Replace(request.URL.Path, "/apis/kubebao.org/", "/apis/openbao.org/", 1)
		recorded := httptest.NewRecorder()
		backend.Config.Handler.ServeHTTP(recorded, request)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(recorded.Code)
		body := bytes.ReplaceAll(recorded.Body.Bytes(), []byte("openbao.org/v1alpha1"), []byte("kubebao.org/v1alpha1"))
		if status != "" && strings.HasSuffix(r.URL.Path, "/openbaoclusters/prod") {
			body = bytes.Replace(body, []byte(`"status":{`), []byte(`"status":{`+status+","), 1)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestNativeObservationBundleAndOfflineDiagnosis(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, status, format string }{
		{"previous", "", "v3"},
		{"voters", `"voters":{"readyReplicas":1,"updatedReplicas":1}`, "v4"},
		{"active", `"operations":{"upgrade":{"active":{
			"executionID":"run","strategy":"RollingUpdate","fromVersion":"2.6.3","targetVersion":"2.6.4",
			"stage":"UpdatingVoters"}}}`, "v4"},
		{"last", `"operations":{"upgrade":{"last":{
			"executionID":"run","strategy":"RollingUpdate","fromVersion":"2.6.3","targetVersion":"2.6.4",
			"outcome":"Succeeded"}}}`, "v4"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkNativeArchive(t, tc.status, tc.format) })
	}
}

func checkNativeArchive(t *testing.T, status, format string) {
	t.Helper()
	server := nativeDoctorServerWithStatus(t, status)
	kubeconfig := statusConfig(t, server.URL)
	path := filepath.Join(t.TempDir(), "native.tar.gz")
	collectNativeArchive(t, kubeconfig, path, format)
	server.Close()
	stored, err := bundle.Read(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Manifest.FormatVersion != format || stored.Capture == nil || len(stored.Capture.Clusters) != 1 {
		t.Fatal("bundle lost the current format or normalized capture")
	}
	if format == "v4" {
		mislabeled := stored
		mislabeled.Manifest.FormatVersion = "v3"
		if mislabeled.Validate() == nil {
			t.Fatal("accepted public status in an older archive format")
		}
	}
	capture, err := json.Marshal(stored.Capture)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(stored.Manifest.Policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{
		"schemaVersion", "ruleSetVersion", "adapterContract", "approvedContracts", "restoreUIDBindingContracts",
	} {
		if bytes.Contains(capture, []byte(removed)) || bytes.Contains(policy, []byte(removed)) {
			t.Fatal("bundle retains removed evidence or rule version metadata")
		}
	}
	if stored.Snapshot().Target.APIGroup != "kubebao.org" {
		t.Fatal("bundle lost native target identity")
	}
	var stdout, stderr bytes.Buffer
	if code := direct(context.Background(), []string{"doctor", "--bundle", path, "-o", "json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("native offline diagnosis: code=%d output=%s stderr=%s", code, &stdout, &stderr)
	}
	var replay diagnosticReport
	if err := json.Unmarshal(stdout.Bytes(), &replay); err != nil {
		t.Fatal(err)
	}
	expected := diagnosticResultWithPolicy(stored.Snapshot(), "warning", stored.Manifest.Policy)
	if replay.Source != "bundle" || !reflect.DeepEqual(replay.Findings, expected.Findings) ||
		!reflect.DeepEqual(replay.Coverage, expected.Coverage) || !replay.AnalysisTime.Equal(stored.Manifest.CompletedAt) {
		t.Fatal("native capture does not replay with identical findings, coverage, and reference time")
	}
}

func collectNativeArchive(t *testing.T, kubeconfig, path, format string) {
	t.Helper()
	for _, command := range [][]string{
		{"status", "prod", "--kubeconfig", kubeconfig, "-o", "json"},
		{"doctor", "prod", "--kubeconfig", kubeconfig, "-o", "json"},
		{"support-bundle", "prod", "--kubeconfig", kubeconfig, "--output-file", path, "-o", "json"},
	} {
		t.Run(command[0], func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := direct(context.Background(), command, &stdout, &stderr); code != 0 {
				t.Fatalf("native %s: code=%d output=%s stderr=%s", command[0], code, &stdout, &stderr)
			}
			if command[0] == "support-bundle" {
				var result bundleResult
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.FormatVersion != format {
					t.Fatalf("capture format = %q, want %q (%v)", result.FormatVersion, format, err)
				}
			}
			if !json.Valid(stdout.Bytes()) || strings.Contains(stdout.String(), "PRIVATE_CANARY") {
				t.Fatal("invalid or unapproved native command output")
			}
			for _, removed := range []string{`"ruleSetVersion"`, `"adapterContract"`, `"approvedContracts"`, `"adapter"`} {
				if bytes.Contains(stdout.Bytes(), []byte(removed)) {
					t.Fatal("native command output contains removed projection or rule metadata")
				}
			}
		})
	}
}

const currentCluster = `{"apiVersion":"kubebao.org/v1alpha1","kind":"OpenBaoCluster",
 "metadata":{"name":"prod","namespace":"context-namespace","uid":"uid-1","resourceVersion":"42","generation":3},
 "spec":{"version":"2.6.4","replicas":3},"status":{"observedGeneration":3,"currentVersion":"2.6.3",
 "readyReplicas":1,"voters":{"readyReplicas":3,"updatedReplicas":0},
 "openbao":{"version":"2.6.3","sealedReplicas":0},
 "operations":{"upgrade":{
 "active":{"strategy":"RollingUpdate","executionID":"run-2","fromVersion":"2.6.3","targetVersion":"2.6.4","stage":"UpdatingVoters"},
 "last":{"strategy":"BlueGreen","executionID":"run-1","fromVersion":"2.6.3","targetVersion":"2.6.4",
 "outcome":"RolledBack","reason":"PROVIDER_CANARY"}}},
 "conditions":[{"type":"Available","status":"True","observedGeneration":3},
 {"type":"VoterTemplateCurrent","status":"False","observedGeneration":3}]}}`

func nativeCommand(t *testing.T, document string, code int, args ...string) map[string]any {
	t.Helper()
	reads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
		}
		const base = "/apis/kubebao.org/v1alpha1"
		const collection = base + "/namespaces/context-namespace/openbaoclusters"
		var body string
		switch r.URL.Path {
		case base:
			body = `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"kubebao.org/v1alpha1",
   "resources":[{"name":"openbaoclusters","kind":"OpenBaoCluster","namespaced":true}]}`
		case collection:
			reads++
			body = `{"apiVersion":"kubebao.org/v1alpha1","kind":"OpenBaoClusterList",
 "metadata":{"resourceVersion":"11"},"items":[` + document + `]}`
		case collection + "/prod":
			reads++
			body = document
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	args = append(args, "--kubeconfig", statusConfig(t, server.URL), "--api-group", "kubebao.org", "-o", "json")
	var stdout, stderr bytes.Buffer
	rc := direct(context.Background(), args, &stdout, &stderr)
	server.Close()
	if rc != code || reads != 1 {
		t.Fatalf("%v: exit %d, reads=%d, %s %s", args, rc, reads, &stdout, &stderr)
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report["schemaVersion"] != "v2" || strings.Contains(stdout.String(), "normalizedEvidence") ||
		strings.Contains(stdout.String(), "PROVIDER_CANARY") || strings.Contains(stdout.String(), "associations") {
		t.Fatalf("ordinary output includes extra data or wrong schema: %s", &stdout)
	}
	return report
}

func TestOrdinaryReadsShareTheActivePoolAndSeparateUpgradeAttempts(t *testing.T) {
	t.Parallel()
	report := nativeCommand(t, currentCluster, 0, "status", "prod")
	inventory := nativeCommand(t, currentCluster, 0, "list")
	status := report["observation"].(map[string]any)
	row := inventory["clusters"].([]any)[0].(map[string]any)["observation"].(map[string]any)
	delete(row, "collectedAt")
	delete(status, "collectedAt")
	if !reflect.DeepEqual(row, status) {
		t.Fatalf("row=%v, status=%v", row, status)
	}
	voters := row["voters"].(map[string]any)
	active := voters["active"].(map[string]any)
	if voters["ready"].(map[string]any)["value"] != float64(3) ||
		active["updatedReplicas"].(map[string]any)["value"] != float64(0) ||
		row["available"] != "True" || row["voterTemplateCurrent"] != "False" ||
		row["installedVersion"] != "2.6.3" || row["requestedVersion"] != "2.6.4" ||
		row["activeUpgrade"].(map[string]any)["executionID"] != "run-2" ||
		row["lastUpgrade"].(map[string]any)["outcome"] != "RolledBack" {
		t.Fatal(row)
	}
	check := nativeCommand(t, currentCluster, 0, "check", "prod", "--require", "available")
	if check["reason"] != "available" || check["observation"] != nil || check["restoreTest"] != nil {
		t.Fatal(check)
	}
}

func TestOrdinaryReadsNeverPromoteAStaleCondition(t *testing.T) {
	t.Parallel()
	stale := strings.Replace(currentCluster, `"generation":3`, `"generation":4`, 1)
	status := nativeCommand(t, stale, 0, "status", "prod")["observation"].(map[string]any)
	if status["available"] != "Unknown" || status["voterTemplateCurrent"] != "Unknown" {
		t.Fatal(status)
	}
	check := nativeCommand(t, stale, 3, "check", "prod", "--require", "available")
	if check["reason"] != "cluster_generation_unconfirmed" {
		t.Fatal(check)
	}
}
