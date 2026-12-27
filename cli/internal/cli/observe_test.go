package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/client/adapter"
	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"
)

type observationResult struct {
	ReadOnly   bool                   `json:"readOnly"`
	ResultCode string                 `json:"resultCode"`
	Plan       json.RawMessage        `json:"plan"`
	Submission json.RawMessage        `json:"submission"`
	Assessment *operations.Assessment `json:"assessment"`
}

func observationCall(t *testing.T, config string, args ...string) (int, observationResult) {
	t.Helper()
	args = append(args, "--kubeconfig", config, "--request-timeout", "2s", "-o", "json")
	var stdout, stderr bytes.Buffer
	code := direct(context.Background(), args, &stdout, &stderr)
	var result observationResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid command result: %v; stdout=%s stderr=%s", err, &stdout, &stderr)
	}
	return code, result
}

func privateRequestContents(t *testing.T, file, config, endpoint string) []byte {
	t.Helper()
	//nolint:gosec // The caller creates this request inside t.TempDir.
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(config)) || bytes.Contains(data, []byte(endpoint)) {
		t.Fatal("request file contains local connection configuration")
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("request is not private: %v %v", info, err)
	}
	return data
}

// Build the saved intent from a synthetic read. Each fixture rejects
// every HTTP method except GET, including during test setup.
func originalCluster(t *testing.T, config, group string) (shared.Cluster, adapter.Contract) {
	t.Helper()
	client, err := collect.NewClient(collect.Options{Kubeconfig: config, Name: "prod", APIGroup: group, RequestTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	snap := client.Collect(t.Context())
	if snap.ResultCode != "completed" {
		t.Fatalf("fixture read: %+v", snap.Collection)
	}
	return *snap.NormalizedEvidence.Clusters[0].Observation, client.Contract()
}

func savePlan(t *testing.T, path string, r control.Request) []byte {
	t.Helper()
	r.FormatVersion = "kubebao-control-request/v1"
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if r.Restart != nil {
		return saved["restart"]
	}
	return saved["control"]
}

func (f *controlFixture) save(t *testing.T, config, file, action string) []byte {
	t.Helper()
	cluster, contract := originalCluster(t, config, f.group)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation = 2
	prepare := operations.PreparePause
	switch action {
	case "pause", "resume":
		f.paused = action == "pause"
	case "enable", "disable":
		f.maintenance = action == "enable"
		prepare = operations.PrepareMaintenance
	default:
		t.Fatal("unknown request")
	}
	plan, err := prepare(cluster, contract, action == "pause" || action == "enable")
	if err != nil {
		t.Fatal(err)
	}
	return savePlan(t, file, control.Request{Control: &plan})
}

func (f *restartFixture) save(t *testing.T, config, file string) []byte {
	t.Helper()
	cluster, contract := originalCluster(t, config, f.group)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation = 2
	f.marker = "2026-03-16T13:10:30Z"
	plan, err := operations.PrepareRestart(cluster, contract, f.marker)
	if err != nil {
		t.Fatal(err)
	}
	return savePlan(t, file, control.Request{Restart: &plan})
}

func TestObserveControlsReadsOnlyAndRetainsOriginalPlan(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"openbao.org", "kubebao.org"} {
		for _, command := range []string{"pause", "resume", "enable", "disable"} {
			t.Run(group+"/"+command, func(t *testing.T) {
				f := &controlFixture{group: group}
				server := f.serve(t)
				config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
				original := f.save(t, config, file, command)
				before := privateRequestContents(t, file, config, server.URL)
				code, result := observationCall(t, config, "observe", "--request-file", file)
				if code != 0 || result.ResultCode != "observed" || !result.ReadOnly || result.Submission != nil ||
					result.Assessment == nil || !bytes.Equal(result.Plan, original) {
					t.Fatalf("read-only observation: %d %+v", code, result)
				}
				//nolint:gosec // Read the same test-owned file to verify observation does not rewrite it.
				after, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("observation changed request: %v", err)
				}
			})
		}
	}
}

func TestObserveControlIncompleteAndBlockedEvidenceCannotSubmit(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"replacement", "paused", "denied", "timeout", "pending"} {
		t.Run(scenario, func(t *testing.T) {
			f := &controlFixture{}
			server := f.serve(t)
			config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
			f.save(t, config, file, "enable")
			f.mu.Lock()
			switch scenario {
			case "replacement":
				f.replacement = true
			case "paused":
				f.paused = true
			case "denied":
				f.deniedWorkloads = true
			default:
				f.stalled = true
			}
			f.mu.Unlock()
			args := []string{"observe", "--request-file", file}
			want := "observation_incomplete"
			switch scenario {
			case "replacement":
				want = "resource_replaced"
			case "paused":
				want = "observation_blocked"
			case "timeout":
				args = append(args, "--wait", "--wait-timeout", "1s", "--poll-interval", "5s")
				want = "wait_incomplete"
			}
			code, result := observationCall(t, config, args...)
			if code != 3 || result.ResultCode != want || !result.ReadOnly || result.Submission != nil {
				t.Fatalf("unsafe or incorrect observation: %d %+v", code, result)
			}
			paused, _, _ := f.state()
			if scenario == "paused" && !paused {
				t.Fatal("observation resumed reconciliation")
			}
		})
	}
}

func TestObserveRestartUsesSavedMarker(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"observed", "later-marker", "replacement", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			f := &restartFixture{}
			server := f.serve(t)
			config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "restart.json")
			f.save(t, config, file)
			saved, err := control.ReadRequest(context.Background(), file)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			if scenario == "later-marker" {
				f.marker = "2099-01-01T00:00:00Z"
			}
			if scenario == "replacement" {
				f.replacement = true
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if scenario == "cancelled" {
				f.cancelWorkload = cancel
			}
			f.mu.Unlock()
			var stdout, stderr bytes.Buffer
			code := direct(
				ctx,
				[]string{"observe", "--request-file", file, "--kubeconfig", config, "-o", "json"},
				&stdout,
				&stderr,
			)
			var result control.RestartReport
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatalf("decode: %v stdout=%s stderr=%s", err, &stdout, &stderr)
			}
			wantCode := 3
			if scenario == "observed" {
				wantCode = 0
			}
			if code != wantCode || !result.ReadOnly || result.Plan.RestartAt != saved.Restart.RestartAt ||
				bytes.Contains(stdout.Bytes(), []byte(`"submission"`)) {
				t.Fatalf("restart continuation changed request: %d %+v", code, result)
			}
			if scenario == "replacement" && f.workloadRequests.Load() != 0 {
				t.Fatal("read workloads for replacement UID")
			}
		})
	}
}

func TestObserveRejectsWrongOriginBeforeNetworkReads(t *testing.T) {
	t.Parallel()
	f := &controlFixture{}
	server := f.serve(t)
	config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
	f.save(t, config, file, "pause")
	var requests atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); http.NotFound(w, nil) }))
	defer other.Close()
	code, report := observationCall(t, statusConfig(t, other.URL), "observe", "--request-file", file)
	if code != 1 || report.ResultCode != "invalid_request_target" || requests.Load() != 0 {
		t.Fatalf("wrong origin read: %d %+v requests=%d", code, report, requests.Load())
	}
}

func TestSavedRequestValidationAndFileSafetyPrecedeCredentials(t *testing.T) {
	t.Parallel()
	f := &controlFixture{}
	server := f.serve(t)
	file := filepath.Join(t.TempDir(), "request.json")
	f.save(t, statusConfig(t, server.URL), file, "pause")
	//nolint:gosec // The fixture writes this request in t.TempDir.
	valid, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{
		[]byte(`{}`), []byte(`{"formatVersion":"kubebao-control-request/v1"}`), []byte(`null`),
		append(valid, valid...), []byte(strings.Repeat("x", 32769)),
		bytes.Replace(valid, []byte(`"formatVersion":`), []byte(`"formatVersion":"other","formatVersion":`), 1),
		bytes.Replace(valid, []byte(`"control":`), []byte(`"unknown":`), 1),
		bytes.Replace(valid, []byte(`"control":`), []byte(`"restart":{},"control":`), 1),
		bytes.Replace(valid, []byte(`"enabled":true`), []byte(`"enabled":null`), 1),
		bytes.Replace(valid, []byte(`"enabled":true`), []byte(`"enabled":false,"enabled":true`), 1),
		bytes.Replace(valid, []byte(`"enabled":true`), []byte(`"enabled":true,"password":"PRIVATE_REQUEST_CANARY"`), 1),
		[]byte(`{"formatVersion":"kubebao-control-request/v1","control":null}`),
	} {
		bad := filepath.Join(t.TempDir(), "bad.json")
		//nolint:gosec // Only malformed JSON bytes vary; the destination is always inside t.TempDir.
		if err := os.WriteFile(bad, data, 0o600); err != nil {
			t.Fatal(err)
		}
		assertRejectedRequest(t, bad)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	assertRejectedRequest(t, link)
	//nolint:gosec // A group-readable synthetic request must be refused.
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatal(err)
	}
	assertRejectedRequest(t, file)
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	assertRejectedRequest(t, filepath.Dir(file)+"/missing/../request.json")
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	assertRejectedRequest(t, fifo)
	assertRejectedRequest(t, t.TempDir())
}

func assertRejectedRequest(t *testing.T, path string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := direct(
		context.Background(),
		[]string{"observe", "--request-file", path, "--kubeconfig", "/missing/config"},
		&stdout,
		&stderr,
	)
	if code != 1 || stdout.Len() != 0 || strings.Contains(stderr.String(), "kubeconfig") ||
		strings.Contains(stderr.String(), "PRIVATE_REQUEST_CANARY") {
		t.Fatalf("invalid request reached credentials or leaked input: %d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}

func TestObserveScopeFlagsFailBeforeCredentialLoading(t *testing.T) {
	t.Parallel()
	f := &controlFixture{}
	server := f.serve(t)
	file := filepath.Join(t.TempDir(), "request.json")
	f.save(t, statusConfig(t, server.URL), file, "pause")
	for _, extra := range [][]string{{"-n", "other"}, {"--api-group", "openbao.org"}, {"--dry-run"}} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"observe", "--request-file", file, "--kubeconfig", "/missing/config"}, extra...)
		if code := direct(context.Background(), args, &stdout, &stderr); code != 1 ||
			strings.Contains(stderr.String(), "cannot load kubeconfig") || stdout.Len() != 0 {
			t.Fatalf("invalid scope reached credentials: %d stdout=%s stderr=%s", code, &stdout, &stderr)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	cancel()
	if _, err := control.ReadRequest(ctx, file); err == nil {
		t.Fatal("cancelled request read succeeded")
	}
}

func TestReadOnlyObservationTextAndOutputFailure(t *testing.T) {
	t.Parallel()
	f := &controlFixture{stalled: true}
	server := f.serve(t)
	config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
	f.save(t, config, file, "pause")
	args := []string{"observe", "--request-file", file, "--kubeconfig", config}
	var stdout, stderr bytes.Buffer
	code := direct(context.Background(), args, &stdout, &stderr)
	if code != 3 || !strings.Contains(stdout.String(), "Read-only observation.") || strings.Contains(stdout.String(), "was submitted") ||
		!strings.Contains(
			stdout.String(),
			"--request-file "+file,
		) || !strings.Contains(stdout.String(), "--kubeconfig FILE") || strings.Contains(stdout.String(), config) ||
		!strings.Contains(stdout.String(), "--api-group kubebao.org") {
		t.Fatalf("misleading continuation text: %d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if code := direct(context.Background(), args, failingWriter{}, &stderr); code != 1 {
		t.Fatal("output failure lost the write error")
	}
}

func TestObserveWaitDiscardsEarlierAssessmentAfterReplacement(t *testing.T) {
	t.Parallel()
	f := &controlFixture{stalled: true}
	var reads atomic.Int32
	f.onGet = func() {
		if reads.Add(1) >= 3 {
			f.replacement = true
		}
	}
	server := f.serve(t)
	config, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "request.json")
	f.save(t, config, file, "pause")
	code, result := observationCall(t, config, "observe", "--request-file", file, "--wait", "--poll-interval", "100ms")
	if code != 3 || result.ResultCode != "resource_replaced" || result.Assessment != nil {
		t.Fatalf("earlier assessment survived replacement: %d %+v", code, result)
	}
}
