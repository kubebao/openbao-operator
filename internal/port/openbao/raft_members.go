package openbao

import (
	"fmt"
	"strings"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// RaftMembers indexes a single configuration by the Pod address in the
// cluster's headless Service. Node IDs can differ from Pod names.
type RaftMembers map[string]RaftMember

// RaftMember retains the identity and role needed for a topology decision.
// Log positions can change between two reads of the same configuration.
type RaftMember struct {
	ID, Host      string
	Voter, Leader bool
}

// MembersByPod requires an unambiguous membership with one voting leader.
// Copy the values before another read can change a shared response.
func MembersByPod(cluster *api.OpenBaoCluster, config *RaftConfigurationResponse) (RaftMembers, error) {
	if cluster == nil {
		return nil, fmt.Errorf("cannot identify members without a cluster and Raft configuration")
	}
	return MembersForService(resourceidentity.HeadlessServiceName(cluster), cluster.Namespace, config)
}

// MembersForService checks a Raft configuration against the headless Service.
// Upgrade Jobs receive the Service identity without an OpenBaoCluster object.
func MembersForService(service, namespace string, config *RaftConfigurationResponse) (RaftMembers, error) {
	if config == nil || service == "" || namespace == "" {
		return nil, fmt.Errorf("expected a Raft configuration and namespaced Service")
	}
	suffix := "." + service + "." + namespace + ".svc"
	members := make(RaftMembers, len(config.Config.Servers))
	// Pod names and node IDs share one identity space. The same server
	// can use its Pod name as its ID, but cannot claim another Pod's name.
	seen := make(map[string]bool, len(config.Config.Servers))
	hasLeader := false
	for _, server := range config.Config.Servers {
		host, err := RaftMemberHost(server.Address)
		pod, local := strings.CutSuffix(host, suffix)
		if err != nil || !local || pod == "" || strings.Contains(pod, ".") {
			return nil, fmt.Errorf("observed Raft address does not identify a Pod in the cluster Service")
		}
		if server.NodeID == "" || seen[server.NodeID] || seen[pod] {
			return nil, fmt.Errorf("ambiguous Raft member identity")
		}
		seen[server.NodeID], seen[pod] = true, true
		members[pod] = RaftMember{ID: server.NodeID, Host: host, Voter: server.Voter, Leader: server.Leader}
		if server.Leader {
			if hasLeader || !server.Voter {
				return nil, fmt.Errorf("expected a single voting Raft leader")
			}
			hasLeader = true
		}
	}
	if !hasLeader {
		return nil, fmt.Errorf("waiting for one Raft leader")
	}
	return members, nil
}

// HasVoters requires exactly the published ordinals, allowing readers
// only outside the voter pool. Duplicate Pod addresses fail in MembersByPod.
func (members RaftMembers) HasVoters(set string, replicas int32) bool {
	if replicas < 1 {
		return false
	}
	count := int32(0)
	for pod, member := range members {
		ordinal, belongs := resourceidentity.StatefulSetPodOrdinal(set, pod)
		_, named := resourceidentity.StatefulSetPodOrdinal(set, member.ID)
		if member.Voter != belongs || (named && member.ID != pod) || ordinal >= int64(replicas) {
			return false
		}
		if member.Voter {
			count++
		}
	}
	return count == replicas
}
