package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/operations"
)

// One sample consists of both LISTs and the subsequent verification GET.
// The controller lowers the partition as it replaces higher ordinals first.
type rollingPartitionFixture struct {
	partitions []int
	round      int
}

func (p *rollingPartitionFixture) respond(t *testing.T, w http.ResponseWriter, r *http.Request, f *restartFixture) {
	t.Helper()
	partition := p.partitions[min(p.round, len(p.partitions)-1)]
	meta := map[string]any{"resourceVersion": strconv.Itoa(100 + p.round)}
	if strings.HasSuffix(r.URL.Path, "/statefulsets") {
		set := f.statefulSet()
		spec, status := set["spec"].(map[string]any), set["status"].(map[string]any)
		spec["replicas"] = 3
		strategy := spec["updateStrategy"].(map[string]any)
		strategy["rollingUpdate"] = map[string]any{"partition": partition}
		set["metadata"].(map[string]any)["generation"] = 10 + p.round
		status["observedGeneration"] = 10 + p.round
		status["replicas"], status["readyReplicas"], status["currentReplicas"], status["updatedReplicas"] = 3, 3, 3, 3-partition
		if partition != 0 {
			status["currentRevision"], status["currentReplicas"] = "revision-old", partition
		}
		restartJSON(t, w, map[string]any{
			"kind": "StatefulSetList", "apiVersion": "apps/v1", "metadata": meta, "items": []any{set},
		})
		return
	}
	var pods []any
	for ordinal := range 3 {
		pod := f.pod()
		metadata := pod["metadata"].(map[string]any)
		metadata["name"], metadata["uid"] = fmt.Sprintf("prod-%d", ordinal), fmt.Sprintf("new-%d", ordinal)
		if ordinal < partition {
			metadata["uid"] = fmt.Sprintf("old-%d", ordinal)
			metadata["labels"].(map[string]any)["controller-revision-hash"] = "revision-old"
			metadata["annotations"].(map[string]any)["openbao.org/restart-at"] = "previous-marker"
		}
		pods = append(pods, pod)
	}
	p.round++
	restartJSON(t, w, map[string]any{"kind": "PodList", "apiVersion": "v1", "metadata": meta, "items": pods})
}

func TestObserveRestartPartitionProgress(t *testing.T) {
	t.Parallel()
	f := &restartFixture{rollout: &rollingPartitionFixture{partitions: []int{3, 2, 1, 0}}}
	server := f.serve(t)
	cfg, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "restart.json")
	original := f.save(t, cfg, file)
	before := privateRequestContents(t, file, cfg, server.URL)
	code, observed := observationCall(
		t,
		cfg,
		"observe",
		"--request-file",
		file,
		"--wait",
		"--poll-interval",
		"100ms",
		"--wait-timeout",
		"4s",
	)
	if code != 0 || !observed.ReadOnly || observed.ResultCode != "observed" || observed.Submission != nil || observed.Assessment == nil ||
		observed.Assessment.State != operations.AssessmentObserved || !bytes.Equal(observed.Plan, original) ||
		f.workloadRequests.Load() != 8 {
		t.Fatalf("observation stopped at a partition or repeated the request: exit=%d, reads=%d, assessment=%+v",
			code, f.workloadRequests.Load(), observed.Assessment)
	}
	if !bytes.Equal(before, privateRequestContents(t, file, cfg, server.URL)) {
		t.Fatal("observation modified the original request")
	}
}

func TestRestartStalledPartitionAndUnsupportedStrategy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, workload, result string
		state                  operations.AssessmentState
		reason                 operations.AssessmentReason
	}{
		{"stalled", "", "wait_incomplete", operations.AssessmentPending, operations.ReasonRestartPartition},
		{"unsupported", "on-delete", "observation_blocked", operations.AssessmentBlocked, operations.ReasonRestartStrategy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &restartFixture{workload: tc.workload, rollout: &rollingPartitionFixture{partitions: []int{2}}}
			server := f.serve(t)
			cfg, file := statusConfig(t, server.URL), filepath.Join(t.TempDir(), "restart.json")
			f.save(t, cfg, file)
			code, r := observationCall(
				t,
				cfg,
				"observe",
				"--request-file",
				file,
				"--wait",
				"--wait-timeout",
				"350ms",
				"--poll-interval",
				"1s",
			)
			if code != 3 || r.ResultCode != tc.result || r.Submission != nil || r.Assessment == nil || r.Assessment.State != tc.state ||
				!slices.Contains(r.Assessment.Reasons, tc.reason) || f.workloadRequests.Load() != 2 {
				t.Fatalf("wrong result for a stalled rollout: %d %s %+v", code, r.ResultCode, r.Assessment)
			}
			if tc.state == operations.AssessmentPending {
				if r.Assessment.Configured.Value == nil || !*r.Assessment.Configured.Value ||
					r.Assessment.OperatorObserved.Value == nil || *r.Assessment.OperatorObserved.Value {
					t.Fatalf("a partially rolled StatefulSet confirmed convergence: %+v", r.Assessment)
				}
			}
			if got := control.OrderedReasons(r.Assessment)[0]; got != tc.reason {
				t.Fatalf("primary reason %s, expected %s", got, tc.reason)
			}
		})
	}
}
