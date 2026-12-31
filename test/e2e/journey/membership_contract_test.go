package journey

import (
	"errors"
	"fmt"
	"testing"

	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func voterCases(create, grow, reduce bool) []Registration {
	return withFilteredCases(Registration{CreateVoters, create}, Registration{GrowVoters, grow}, Registration{ReduceVoters, reduce})
}

func TestVoterPrerequisites(t *testing.T) {
	for mask := range 8 {
		cases := voterCases(mask&1 != 0, mask&2 != 0, mask&4 != 0)
		_, err := PlanCases(cases)
		if (err == nil) != (mask == 0 || mask == 1 || mask == 3 || mask == 7) {
			t.Errorf("selection %03b: %v", mask, err)
		}
	}
	cases := voterCases(true, true, true)
	cases[1], cases[2] = cases[2], cases[1]
	if _, err := PlanCases(cases); err == nil {
		t.Fatal("accepted a later producer")
	}
	p, err := PlanCases(voterCases(true, true, true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.BeginCase(GrowVoters, "source"); err == nil {
		t.Fatal("the plan supplied an unobserved one-voter state")
	}
	finish := func(id string, check error, actions ...Action) error {
		run, err := p.BeginCase(id, "source")
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range actions {
			if err := run.Permit(action, "source"); err != nil {
				t.Fatal(err)
			}
		}
		return run.Finalize(func() error { return check })
	}
	if err := finish(CreateVoters, nil, WriteMarker); err != nil {
		t.Fatal(err)
	}
	if _, err := p.BeginCase(GrowVoters, "replacement"); err == nil {
		t.Fatal("a replacement inherited a completed case")
	}
	if err := finish(GrowVoters, nil, IncreaseVoters); err == nil {
		t.Fatal("missing trigger was accepted")
	}
	if err := finish(GrowVoters, errors.New("wrong voters"), IncreaseVoters, RefreshQuorum); err == nil {
		t.Fatal("missing voters were accepted")
	}
	if _, err := p.BeginCase(ReduceVoters, "source"); err == nil {
		t.Fatal("a failed growth authorized reduction")
	}
	if err := finish(GrowVoters, nil, IncreaseVoters, RefreshQuorum); err != nil {
		t.Fatal(err)
	}
	if err := finish(ReduceVoters, nil, DecreaseVoters, RefreshQuorum, WriteSmoke); err != nil {
		t.Fatal(err)
	}
}

func observedVoters(generation int64, count int32) *VoterStage {
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "tenant", UID: "source", Generation: generation}}
	c.Spec.Replicas = count
	live := c.DeepCopy()
	live.Status.ObservedGeneration = generation
	live.Annotations = map[string]string{"e2e.openbao.org/reconcile-trigger": "refresh"}
	pool := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "tenant", UID: "pool", Generation: 6,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}}}
	pool.Spec.Replicas = ptr.To(count)
	pool.Status = apps.StatefulSetStatus{ObservedGeneration: 6, ReadyReplicas: count, Replicas: count}
	live.Status.ControllerState = &api.ClusterControllerState{Installation: &api.InstallationState{Voters: &api.InstalledPool{StatefulSetUID: "pool", Generation: 6, RequestGeneration: generation}}}
	s := &VoterStage{Request: c, Observed: live, Pool: pool, MinQuorum: int(count), Trigger: "refresh", Marker: "before-source", Smoke: "still-responsive-after-3-to-1"}
	s.Autopilot = bao.RaftAutopilotStateResponse{Healthy: true, Leader: "demo-0", Servers: map[string]bao.RaftAutopilotServerState{}}
	for i := range count {
		id := fmt.Sprintf("demo-%d", i)
		s.Autopilot.Voters = append(s.Autopilot.Voters, id)
		s.Autopilot.Servers[id] = bao.RaftAutopilotServerState{ID: id, Healthy: true}
		s.Configuration.Config.Servers = append(s.Configuration.Config.Servers, bao.RaftServer{NodeID: id, Voter: true, Leader: i == 0})
	}
	return s
}

func TestVoterEvidence(t *testing.T) {
	initial, grown, reduced := observedVoters(1, 1), observedVoters(2, 3), observedVoters(3, 1)
	// Configuration and health responses are sets, independently ordered.
	grown.Autopilot.Voters[0], grown.Autopilot.Voters[1] = grown.Autopilot.Voters[1], grown.Autopilot.Voters[0]
	if err := errors.Join(initial.Verify(CreateVoters, nil), grown.Verify(GrowVoters, initial), reduced.Verify(ReduceVoters, grown)); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*VoterStage){
		"stale request":      func(s *VoterStage) { s.Observed.Status.ObservedGeneration = 2 },
		"stale installation": func(s *VoterStage) { s.Observed.Status.ControllerState.Installation.Voters.RequestGeneration = 2 },
		"wrong published pool": func(s *VoterStage) {
			s.Observed.Status.ControllerState.Installation.Voters.StatefulSetUID = "different-pool"
		},
		"pool still changing":    func(s *VoterStage) { s.Pool.Status.ObservedGeneration = 5 },
		"stale pool publication": func(s *VoterStage) { s.Observed.Status.ControllerState.Installation.Voters.Generation = 5 },
		"different cluster":      func(s *VoterStage) { s.Observed.UID = "another-cluster" },
		"foreign owner":          func(s *VoterStage) { s.Pool.OwnerReferences = nil },
		"recreated serving pool": func(s *VoterStage) {
			s.Pool.UID = "new-statefulset"
			s.Observed.Status.ControllerState.Installation.Voters.StatefulSetUID = "new-statefulset"
		},
		"old replica count":     func(s *VoterStage) { s.Pool.Status.Replicas = 3 },
		"wrong quorum":          func(s *VoterStage) { s.MinQuorum = 3 },
		"trigger ignored":       func(s *VoterStage) { s.Observed.Annotations = nil },
		"removed voter remains": func(s *VoterStage) { s.Configuration.Config.Servers[0].NodeID = "demo-1" },
		"not voting":            func(s *VoterStage) { s.Configuration.Config.Servers[0].Voter = false },
		"split leader":          func(s *VoterStage) { s.Configuration.Config.Servers[0].Leader = false },
		"stale native member": func(s *VoterStage) {
			s.Autopilot.Servers["demo-1"] = bao.RaftAutopilotServerState{ID: "demo-1", Healthy: true}
		},
		"individually unhealthy": func(s *VoterStage) {
			s.Autopilot.Servers["demo-0"] = bao.RaftAutopilotServerState{ID: "demo-0", Healthy: false}
		},
		"foreign leader":    func(s *VoterStage) { s.Autopilot.Leader = "outside-membership" },
		"unhealthy":         func(s *VoterStage) { s.Autopilot.Healthy = false },
		"non-voter remains": func(s *VoterStage) { s.Autopilot.NonVoters = []string{"demo-1"} },
		"new writes only":   func(s *VoterStage) { s.Marker = "" },
		"old read only":     func(s *VoterStage) { s.Smoke = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := observedVoters(3, 1)
			change(s)
			if s.Verify(ReduceVoters, grown) == nil {
				t.Fatal("accepted incomplete reduction evidence")
			}
		})
	}
	grown.Autopilot.Voters[2] = "demo-0"
	if grown.Verify(GrowVoters, initial) == nil {
		t.Fatal("duplicate voter masked missing member")
	}
}
