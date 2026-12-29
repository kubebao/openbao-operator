package cli

import (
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
)

type controlFixture struct {
	mu                                             sync.Mutex
	group                                          string
	paused, maintenance                            bool
	generation                                     int
	status                                         int
	unknown, stalled, replacement, deniedWorkloads bool
	patches                                        atomic.Int32
	onGet                                          func()
	onPatch                                        func()
}

func (f *controlFixture) state() (bool, bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused, f.maintenance, f.generation
}

func (f *controlFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return f.server(t, false)
}

func (f *controlFixture) server(t *testing.T, allowPatch bool) *httptest.Server {
	t.Helper()
	if f.group == "" {
		f.group = "kubebao.org"
	}
	f.generation = 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodGet && (!allowPatch || r.Method != http.MethodPatch ||
			r.URL.Path != "/apis/"+f.group+"/v1alpha1/namespaces/context-namespace/openbaoclusters/prod") {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/apis/" + f.group + "/v1alpha1":
			_, _ = fmt.Fprintf(
				w,
				`{"apiVersion":"v1",
"kind":"APIResourceList",
"groupVersion":%q,
"resources":[{"name":"openbaoclusters",
"kind":"OpenBaoCluster",
"namespaced":true}]}`,

				f.group+"/v1alpha1",
			)
		case "/apis/" + f.group + "/v1alpha1/namespaces/context-namespace/openbaoclusters/prod":
			if r.Method == http.MethodPatch {
				f.patch(t, w, r)
				return
			}
			if r.Method != http.MethodGet {
				t.Errorf("unexpected method: %s", r.Method)
			}
			if f.onGet != nil {
				f.onGet()
			}
			f.write(w, f.paused, f.maintenance, f.generation)
		case "/apis/apps/v1/namespaces/context-namespace/statefulsets", "/api/v1/namespaces/context-namespace/pods":
			if r.Method != http.MethodGet || r.URL.Query().Get("labelSelector") != "openbao.org/cluster=prod" {
				t.Errorf("unexpected workload scope: %s %s", r.Method, r.URL)
			}
			f.workloads(w, r)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *controlFixture) patch(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.patches.Add(1)
	if f.onPatch != nil {
		f.onPatch()
	}
	if r.Header.Get("Content-Type") != "application/json-patch+json" {
		t.Error("control is not JSON Patch")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return
	}
	var patch []struct {
		Operation string          `json:"op"`
		Path      string          `json:"path"`
		Value     json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &patch) != nil || len(patch) != 4 {
		t.Errorf("invalid patch: %s", raw)
		return
	}
	for i, path := range []string{"/metadata/uid", "/metadata/resourceVersion", "/metadata/generation"} {
		if patch[i].Operation != "test" || patch[i].Path != path {
			t.Errorf("missing guard: %s", raw)
		}
	}
	if patch[3].Operation != "add" {
		t.Errorf("unexpected operation: %s", raw)
	}
	if string(patch[0].Value) != `"cluster"` || string(patch[1].Value) != `"10"` || string(patch[2].Value) != "1" {
		t.Errorf("patch not bound to initial read: %s", raw)
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = fmt.Fprint(w, `{"message":"PRIVATE_CONTROL_CANARY"}`)
		return
	}
	paused, maintenance := f.paused, f.maintenance
	switch patch[3].Path {
	case "/spec/paused":
		if json.Unmarshal(patch[3].Value, &paused) != nil {
			t.Error("invalid pause value")
		}
	case "/spec/maintenance/enabled":
		if json.Unmarshal(patch[3].Value, &maintenance) != nil {
			t.Error("invalid maintenance value")
		}
	default:
		t.Errorf("changed unrelated field: %s", raw)
	}
	if r.URL.Query().Get("dryRun") != "All" {
		f.paused, f.maintenance, f.generation = paused, maintenance, 2
	}
	if f.unknown {
		connection, _, hijackErr := http.NewResponseController(w).Hijack()
		if hijackErr != nil {
			t.Error(hijackErr)
			return
		}
		_ = connection.Close()
		return
	}
	f.write(w, paused, maintenance, 2)
}

func (f *controlFixture) write(w io.Writer, paused, maintenance bool, generation int) {
	uid, status, reason := "cluster", "True", "Ready"
	if paused {
		status, reason = "Unknown", "Paused"
	}
	observed := generation
	if f.stalled && generation > 1 {
		observed = 1
	}
	if f.replacement && generation > 1 {
		uid = "replacement"
	}
	_, _ = fmt.Fprintf(
		w,
		`{"apiVersion":%q,
"kind":"OpenBaoCluster",
"metadata":{"name":"prod",
"namespace":"context-namespace",
"uid":%q,
"resourceVersion":%q,
"generation":%d},
"spec":{"replicas":1,
"paused":%t,
"maintenance":{"enabled":%t}},
"status":{"observedGeneration":%d,
"readyReplicas":1,
"conditions":[{"type":"Available",
"status":%q,
"reason":%q,
"observedGeneration":%d}]}}`,

		f.group+"/v1alpha1",
		uid,
		strconv.Itoa(generation*10),
		generation,
		paused,
		maintenance,
		observed,
		status,
		reason,
		observed,
	)
}

func (f *controlFixture) workloads(w http.ResponseWriter, r *http.Request) {
	if f.deniedWorkloads {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	annotation := "{}"
	if f.maintenance {
		annotation = `{"openbao.org/maintenance":"true"}`
	}
	if strings.Contains(r.URL.Path, "statefulsets") {
		_, _ = fmt.Fprintf(
			w,
			`{"apiVersion":"apps/v1",
"kind":"StatefulSetList",
"metadata":{"resourceVersion":"20"},
"items":[{"apiVersion":"apps/v1",
"kind":"StatefulSet",
"metadata":{"namespace":"context-namespace",
"name":"prod",
"uid":"set",
"generation":1,
"resourceVersion":"20",
"annotations":%s,
"ownerReferences":[{"apiVersion":%q,
"kind":"OpenBaoCluster",
"name":"prod",
"uid":"cluster",
"controller":true}]},
"spec":{"replicas":1,
"selector":{"matchLabels":{"openbao.org/workload-pool":"voter"}},
"template":{"metadata":{"labels":{"openbao.org/workload-pool":"voter"}}}},
"status":{"observedGeneration":1}}]}`,

			annotation,
			f.group+"/v1alpha1",
		)
		return
	}
	_, _ = fmt.Fprintf(
		w,
		`{"apiVersion":"v1",
"kind":"PodList",
"metadata":{"resourceVersion":"20"},
"items":[{"apiVersion":"v1",
"kind":"Pod",
"metadata":{"namespace":"context-namespace",
"name":"prod-0",
"uid":"pod",
"generation":1,
"resourceVersion":"20",
"labels":{"openbao.org/workload-pool":"voter"},
"annotations":%s,
"ownerReferences":[{"apiVersion":"apps/v1",
"kind":"StatefulSet",
"name":"prod",
"uid":"set",
"controller":true}]}}]}`,

		annotation,
	)
}
