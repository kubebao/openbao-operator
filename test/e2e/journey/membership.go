package journey

import (
	"fmt"
	"slices"

	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// VoterStage keeps the write response separate from the later Kubernetes
// and OpenBao observations. The first marker survives both resize requests.
type VoterStage struct {
	Request, Observed      *api.OpenBaoCluster
	Pool                   *apps.StatefulSet
	Configuration          bao.RaftConfigurationResponse
	Autopilot              bao.RaftAutopilotStateResponse
	MinQuorum              int
	Trigger, Marker, Smoke string
}

// CheckPool gates the native reads and is evaluated again at finalization.
func (s *VoterStage) CheckPool() error {
	c, live, pool := s.Request, s.Observed, s.Pool
	if c == nil || c.UID == "" || c.Generation < 1 || live == nil || live.UID != c.UID || live.Generation != c.Generation ||
		live.DeletionTimestamp != nil || live.Spec.Replicas != c.Spec.Replicas || live.Status.ObservedGeneration != c.Generation {
		return fmt.Errorf("missing current observation of the requested cluster generation")
	}
	if pool == nil || pool.UID == "" || pool.Name != c.Name || pool.Namespace != c.Namespace || !metav1.IsControlledBy(pool, c) ||
		pool.DeletionTimestamp != nil || pool.Status.ObservedGeneration != pool.Generation ||
		pool.Spec.Replicas == nil || *pool.Spec.Replicas != c.Spec.Replicas || pool.Status.Replicas != c.Spec.Replicas || pool.Status.ReadyReplicas != c.Spec.Replicas {
		return fmt.Errorf("serving StatefulSet has not converged to %d ready voters", c.Spec.Replicas)
	}
	installation := live.Status.Installation()
	if installation == nil || installation.Voters == nil || installation.Voters.StatefulSetUID != string(pool.UID) ||
		installation.Voters.RequestGeneration != c.Generation || installation.Voters.Generation != pool.Generation {
		return fmt.Errorf("installation does not yet identify request %d and serving generation %d", c.Generation, pool.Generation)
	}
	return nil
}

// CheckRaft checks the two native responses independently. Counts can
// agree while an old voter or a non-voter remains in the configuration.
func (s *VoterStage) CheckRaft() error {
	if s.Request == nil {
		return fmt.Errorf("missing membership request")
	}
	members, health := s.Configuration.Config.Servers, s.Autopilot
	count := int(s.Request.Spec.Replicas)
	if len(members) != count || len(health.Voters) != count || len(health.Servers) != count || len(health.NonVoters) != 0 || !health.Healthy ||
		!slices.Contains(health.Voters, health.Leader) {
		return fmt.Errorf("expected exactly %d healthy voting members with a leader", count)
	}
	for i := range count {
		name := fmt.Sprintf("%s-%d", s.Request.Name, i)
		if !slices.Contains(health.Voters, name) || !health.Servers[name].Healthy ||
			!slices.ContainsFunc(members, func(m bao.RaftServer) bool { return m.Voter && m.NodeID == name && m.Leader == (name == health.Leader) }) {
			return fmt.Errorf("missing voter %s in Raft or Autopilot", name)
		}
	}
	return nil
}

func (s *VoterStage) Verify(id string, prior *VoterStage) error {
	if err := s.CheckPool(); err != nil {
		return err
	}
	c := s.Request
	from, want := int32(3), int32(1)
	if id == GrowVoters {
		from, want = 1, 3
	}
	if c.Spec.Replicas != want || s.MinQuorum != int(want) {
		return fmt.Errorf("expected %d voters and matching public Autopilot min_quorum", want)
	}
	if err := s.CheckRaft(); err != nil {
		return err
	}
	switch id {
	case CreateVoters:
		if prior != nil || s.Marker != "before-"+string(c.UID) {
			return fmt.Errorf("missing authenticated pre-resize value")
		}
		return nil
	case GrowVoters, ReduceVoters:
		if prior == nil || prior.Request == nil || prior.Pool == nil || prior.Request.UID != c.UID || prior.Pool.UID != s.Pool.UID ||
			prior.Request.Generation+1 != c.Generation || prior.Request.Spec.Replicas != from {
			return fmt.Errorf("resize does not continue the preceding cluster and serving pool")
		}
		if s.Trigger == "" || s.Observed.Annotations["e2e.openbao.org/reconcile-trigger"] != s.Trigger {
			return fmt.Errorf("missing reconcile trigger for this resize")
		}
	default:
		return fmt.Errorf("unknown membership case %q", id)
	}
	if s.Marker == "" || s.Marker != prior.Marker || s.Marker != "before-"+string(c.UID) {
		return fmt.Errorf("the original value was not readable after resize")
	}
	if id == ReduceVoters && s.Smoke != "still-responsive-after-3-to-1" {
		return fmt.Errorf("missing authenticated write and read after reduction")
	}
	return nil
}
