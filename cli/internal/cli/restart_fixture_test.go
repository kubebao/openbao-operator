package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type restartFixture struct {
	rollout          *rollingPartitionFixture
	mu               sync.Mutex
	group            string
	runtime          string
	marker           string
	generation       int
	status           int
	unknown          bool
	paused           bool
	maintenance      bool
	blueGreen        bool
	replacement      bool
	workload         string
	cancelWorkload   context.CancelFunc
	patches          atomic.Int32
	workloadRequests atomic.Int32
}

func (f *restartFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return f.server(t, false)
}

func (f *restartFixture) server(t *testing.T, allowPatch bool) *httptest.Server {
	t.Helper()
	if f.group == "" {
		f.group = "kubebao.org"
	}
	f.generation = 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet && (!allowPatch || r.Method != http.MethodPatch ||
			r.URL.Path != "/apis/"+f.group+"/v1alpha1/namespaces/context-namespace/openbaoclusters/prod") {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/apis/" + f.group + "/v1alpha1":
			restartJSON(t, w, map[string]any{
				"apiVersion": "v1", "kind": "APIResourceList", "groupVersion": f.group + "/v1alpha1",
				"resources": []any{map[string]any{"name": "openbaoclusters", "kind": "OpenBaoCluster", "namespaced": true}},
			})
		case "/apis/" + f.group + "/v1alpha1/namespaces/context-namespace/openbaoclusters/prod":
			if r.Method == http.MethodPatch {
				f.patch(t, w, r)
				return
			}
			if r.Method != http.MethodGet {
				t.Errorf("unexpected target method: %s", r.Method)
			}
			restartJSON(t, w, f.cluster())
		case "/apis/apps/v1/namespaces/context-namespace/statefulsets", "/api/v1/namespaces/context-namespace/pods":
			if r.Method != http.MethodGet || r.URL.Query().Get("labelSelector") != "openbao.org/cluster=prod" {
				t.Errorf("unexpected restart workload scope: %s %s", r.Method, r.URL)
			}
			f.workloads(t, w, r)
		default:
			t.Errorf("unexpected restart request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func restartJSON(t *testing.T, w io.Writer, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("write synthetic restart fixture: %v", err)
	}
}

func (f *restartFixture) state() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.marker, f.generation
}

func (f *restartFixture) cluster() map[string]any {
	uid := "cluster"
	if f.replacement && f.generation > 1 {
		uid = "replacement"
	}
	spec := map[string]any{
		"replicas": 1, "version": "2.7.2", "paused": f.paused,
		"upgrade":     map[string]any{"strategy": "RollingUpdate"},
		"maintenance": map[string]any{"enabled": f.maintenance},
	}
	if f.marker != "" || f.runtime == "object" {
		spec["runtime"] = map[string]any{"restartAt": f.marker, "unprojected": "PRIVATE_RESTART_CANARY"}
	} else if f.runtime == "null" {
		spec["runtime"] = nil
	}
	status := map[string]any{
		"observedGeneration":      f.generation,
		"readyReplicas":           1,
		"currentVersion":          "2.7.2",
		"acceptedUpgradeStrategy": "RollingUpdate",
		"conditions": []any{
			map[string]any{"type": "Available", "status": "True", "reason": "Ready", "observedGeneration": f.generation},
		},
	}
	if strings.HasPrefix(f.workload, "generation-lag") && f.marker != "" {
		status["observedGeneration"] = f.generation - 1
		switch f.workload {
		case "generation-lag-paused":
			spec["paused"] = true
		case "generation-lag-requested":
			spec["upgrade"] = map[string]any{"strategy": "BlueGreen"}
		case "generation-lag-accepted":
			status["acceptedUpgradeStrategy"] = "BlueGreen"
		}
	}
	if f.rollout != nil {
		spec["replicas"], status["readyReplicas"] = 3, 3
	}
	if f.blueGreen {
		spec["upgrade"] = map[string]any{"strategy": "BlueGreen"}
		status["acceptedUpgradeStrategy"] = "BlueGreen"
		status["blueGreen"] = map[string]any{"phase": "Idle"}
	}
	return map[string]any{
		"apiVersion": f.group + "/v1alpha1", "kind": "OpenBaoCluster",
		"metadata": map[string]any{
			"name": "prod", "namespace": "context-namespace", "uid": uid,
			"resourceVersion": strconv.Itoa(f.generation * 10), "generation": f.generation,
		},
		"spec": spec, "status": status,
	}
}

func (f *restartFixture) patch(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.patches.Add(1)
	if r.Header.Get("Content-Type") != "application/json-patch+json" {
		t.Error("restart did not submit JSON Patch")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read restart patch: %v", err)
		return
	}
	var patch []struct {
		Operation string          `json:"op"`
		Path      string          `json:"path"`
		Value     json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &patch) != nil || len(patch) != 4 {
		t.Errorf("invalid restart patch: %s", raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for i, path := range []string{"/metadata/uid", "/metadata/resourceVersion", "/metadata/generation"} {
		if patch[i].Operation != "test" || patch[i].Path != path {
			t.Errorf("missing restart guard: %s", raw)
		}
	}
	if string(patch[0].Value) != `"cluster"` || string(patch[1].Value) != fmt.Sprintf("%q", strconv.Itoa(f.generation*10)) ||
		string(patch[2].Value) != strconv.Itoa(f.generation) {
		t.Errorf("restart was not bound to its initial read: %s", raw)
	}
	marker := ""
	if patch[3].Operation != "add" {
		t.Errorf("unexpected restart operation: %s", raw)
	}
	if f.runtime == "object" || f.marker != "" {
		if patch[3].Path != "/spec/runtime/restartAt" || json.Unmarshal(patch[3].Value, &marker) != nil {
			t.Errorf("restart changed an unrelated field: %s", raw)
		}
	} else {
		var runtime map[string]string
		if patch[3].Path != "/spec/runtime" || json.Unmarshal(patch[3].Value, &runtime) != nil || len(runtime) != 1 {
			t.Errorf("restart did not preserve its parent shape: %s", raw)
		}
		marker = runtime["restartAt"]
	}
	if _, err := time.Parse(time.RFC3339Nano, marker); err != nil || marker == f.marker {
		t.Errorf("restart marker is not a new RFC3339 timestamp: %q", marker)
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, `{"message":"PRIVATE_RESTART_CANARY"}`)
		return
	}
	previous, generation := f.marker, f.generation
	f.marker, f.generation = marker, f.generation+1
	if f.unknown {
		connection, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("drop restart response: %v", err)
			return
		}
		_ = connection.Close()
		return
	}
	restartJSON(t, w, f.cluster())
	if r.URL.Query().Get("dryRun") == "All" {
		f.marker, f.generation = previous, generation
	}
}

func (f *restartFixture) workloads(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.workloadRequests.Add(1)
	if f.cancelWorkload != nil {
		f.cancelWorkload()
	}
	if f.workload == "denied" || f.workload == "partial" && r.URL.Query().Get("continue") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	metadata := map[string]any{"resourceVersion": "20"}
	if f.rollout != nil {
		f.rollout.respond(t, w, r, f)
		return
	}
	if strings.Contains(r.URL.Path, "statefulsets") {
		if f.workload == "partial" {
			metadata["continue"] = "tail"
		}
		restartJSON(t, w, map[string]any{
			"apiVersion": "apps/v1", "kind": "StatefulSetList", "metadata": metadata,
			"items": []any{f.statefulSet()},
		})
		return
	}
	restartJSON(t, w, map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": metadata, "items": []any{f.pod()}})
}

func (f *restartFixture) statefulSet() map[string]any {
	strategy := "RollingUpdate"
	if f.workload == "on-delete" {
		strategy = "OnDelete"
	}
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{
			"name": "prod", "namespace": "context-namespace", "uid": "set", "generation": 1, "resourceVersion": "20",
			"ownerReferences": []any{map[string]any{
				"apiVersion": f.group + "/v1alpha1", "kind": "OpenBaoCluster", "name": "prod", "uid": "cluster", "controller": true,
			}},
		},
		"spec": map[string]any{
			"replicas": 1, "selector": map[string]any{"matchLabels": map[string]any{"openbao.org/workload-pool": "voter"}},
			"template": map[string]any{"metadata": map[string]any{
				"labels":      map[string]any{"openbao.org/workload-pool": "voter"},
				"annotations": map[string]any{"openbao.org/restart-at": f.marker},
			}},
			"updateStrategy": map[string]any{"type": strategy, "rollingUpdate": map[string]any{"partition": 0}},
		},
		"status": map[string]any{
			"observedGeneration": 1, "replicas": 1, "readyReplicas": 1, "currentReplicas": 1, "updatedReplicas": 1,
			"currentRevision": "revision-new", "updateRevision": "revision-new",
		},
	}
}

func (f *restartFixture) pod() map[string]any {
	marker, revision, ready := f.marker, "revision-new", "True"
	if f.workload == "wrong-marker" {
		marker = "previous-marker"
	}
	if f.workload == "wrong-revision" {
		revision = "revision-old"
	}
	if f.workload == "not-ready" {
		ready = "False"
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": "prod-0", "namespace": "context-namespace", "uid": "pod", "generation": 1, "resourceVersion": "20",
			"labels":      map[string]any{"openbao.org/workload-pool": "voter", "controller-revision-hash": revision},
			"annotations": map[string]any{"openbao.org/restart-at": marker},
			"ownerReferences": []any{map[string]any{
				"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "prod", "uid": "set", "controller": true,
			}},
		},
		"status": map[string]any{
			"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": ready, "observedGeneration": 1}},
		},
	}
}
