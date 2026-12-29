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
	if cluster == nil || config == nil {
		return nil, fmt.Errorf("cannot identify members without a cluster and Raft configuration")
	}
	suffix := "." + resourceidentity.HeadlessServiceName(cluster) + "." + cluster.Namespace + ".svc"
	members := make(RaftMembers, len(config.Config.Servers))
	ids := make(map[string]bool, len(config.Config.Servers))
	leaders := 0
	for _, server := range config.Config.Servers {
		host, err := RaftMemberHost(server.Address)
		pod, local := strings.CutSuffix(host, suffix)
		if err != nil || !local || pod == "" || strings.Contains(pod, ".") {
			return nil, fmt.Errorf("observed Raft address does not identify a Pod in the cluster Service")
		}
		if server.NodeID == "" || ids[server.NodeID] || members[pod].ID != "" {
			return nil, fmt.Errorf("ambiguous Raft member identity")
		}
		ids[server.NodeID] = true
		members[pod] = RaftMember{ID: server.NodeID, Host: host, Voter: server.Voter, Leader: server.Leader}
		if server.Leader {
			leaders++
		}
	}
	if leaders != 1 {
		return nil, fmt.Errorf("waiting for one Raft leader")
	}
	for pod, member := range members {
		if member.ID != pod && members[member.ID].ID != "" || member.Leader && !member.Voter {
			return nil, fmt.Errorf("observed Raft identity or role conflicts for Pod %s", pod)
		}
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
