package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type controlFixture struct {
	mu                                    sync.Mutex
	group                                 string
	paused, maintenance                   bool
	generation                            int
	stalled, replacement, deniedWorkloads bool
	onGet                                 func()
}

func (f *controlFixture) state() (bool, bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused, f.maintenance, f.generation
}

func (f *controlFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	if f.group == "" {
		f.group = "kubebao.org"
	}
	f.generation = 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("observe sent %s", r.Method)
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
