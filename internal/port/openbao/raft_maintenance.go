package openbao

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"k8s.io/utils/ptr"
)

// BootstrapAutopilot preserves self-init defaults. The initial peer set
// may remain incomplete for hours. Once management is available, the
// operator uses the staged voter count and the configured cleanup policy.
func BootstrapAutopilot() AutopilotConfig {
	return AutopilotConfig{CleanupDeadServers: true, DeadServerLastContactThreshold: "24h", MinQuorum: 3, ServerStabilizationTime: "10s"}
}

// BuildAutopilotConfig resolves the policy for the requested population.
func BuildAutopilotConfig(cluster *openbaov1alpha1.OpenBaoCluster) AutopilotConfig {
	return ManagedAutopilot(&cluster.Spec, cluster.Spec.Replicas)
}

// ManagedAutopilot resolves policy for one stage of a population change.
// The caller supplies the number of voters that must remain at this stage.
func ManagedAutopilot(spec *openbaov1alpha1.OpenBaoClusterSpec, voters int32) AutopilotConfig {
	var overrides openbaov1alpha1.RaftAutopilotConfig
	if c := spec.Configuration; c != nil && c.Raft != nil && c.Raft.Autopilot != nil {
		overrides = *c.Raft.Autopilot
	}
	quorum := minimumQuorum(spec.Profile, voters, overrides)
	return AutopilotConfig{
		MinQuorum: quorum,
		// OpenBao requires a quorum of at least three for automatic cleanup.
		CleanupDeadServers:             ptr.Deref(overrides.CleanupDeadServers, quorum >= 3),
		DeadServerLastContactThreshold: cmp.Or(overrides.DeadServerLastContactThreshold, "5m"),
		ServerStabilizationTime:        cmp.Or(overrides.ServerStabilizationTime, "10s"),
		LastContactThreshold:           cmp.Or(overrides.LastContactThreshold, "10s"),
		MaxTrailingLogs:                int(ptr.Deref(overrides.MaxTrailingLogs, 1000)),
	}
}

func minimumQuorum(profile openbaov1alpha1.Profile, voters int32, overrides openbaov1alpha1.RaftAutopilotConfig) int {
	if n := ptr.Deref(overrides.MinQuorum, 0); n != 0 {
		return int(n)
	}
	if profile == openbaov1alpha1.ProfileHardened || ptr.Deref(overrides.CleanupDeadServers, false) {
		return max(3, int(voters))
	}
	return max(1, int(voters))
}

// IsVoterLeader reports whether the target Pod is the current voting leader.
func IsVoterLeader(config *RaftConfigurationResponse, podName string) bool {
	server, found := findRaftServerForPod(config, podName)
	return found && server.Voter && server.Leader
}

// RaftPeerRemovalAction identifies the next action for a departing Raft peer.
type RaftPeerRemovalAction uint8

const (
	RaftPeerAbsent RaftPeerRemovalAction = iota
	RaftPeerRemove
	RaftPeerStepDown
	RaftPeerRefuseVoter
)

// RaftPeerRemovalDecision contains the membership decision and matched server ID.
type RaftPeerRemovalDecision struct {
	Action   RaftPeerRemovalAction
	ServerID string
}

// DecideRaftPeerRemoval requires leader step-down before removing a departing leader.
// An absent peer needs no further Raft operation.
func DecideRaftPeerRemoval(config *RaftConfigurationResponse, podName string) RaftPeerRemovalDecision {
	server, found := findRaftServerForPod(config, podName)
	if !found {
		return RaftPeerRemovalDecision{Action: RaftPeerAbsent}
	}
	if server.Leader {
		return RaftPeerRemovalDecision{Action: RaftPeerStepDown, ServerID: server.NodeID}
	}
	return RaftPeerRemovalDecision{Action: RaftPeerRemove, ServerID: server.NodeID}
}

// DecideReadReplicaRemoval refuses removal when the departing peer is a voter.
// Read-replica removal does not request leader step-down.
func DecideReadReplicaRemoval(config *RaftConfigurationResponse, podName string) RaftPeerRemovalDecision {
	server, found := findRaftServerForPod(config, podName)
	if !found {
		return RaftPeerRemovalDecision{Action: RaftPeerAbsent}
	}
	if server.Voter {
		return RaftPeerRemovalDecision{Action: RaftPeerRefuseVoter, ServerID: server.NodeID}
	}
	return RaftPeerRemovalDecision{Action: RaftPeerRemove, ServerID: server.NodeID}
}

func findRaftServerForPod(config *RaftConfigurationResponse, podName string) (RaftServer, bool) {
	if config == nil || strings.TrimSpace(podName) == "" {
		return RaftServer{}, false
	}

	for _, server := range config.Config.Servers {
		if server.NodeID == podName || strings.Contains(server.Address, podName+".") {
			return server, true
		}
	}

	return RaftServer{}, false
}

// RaftMemberHost returns the normalized host of a member address on the cluster port.
func RaftMemberHost(address string) (string, error) {
	if strings.Contains(address, "://") {
		parsed, err := url.Parse(address)
		if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Path != "" ||
			parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return "", fmt.Errorf("invalid Raft member address")
		}
		address = parsed.Host
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "8201" || host == "" {
		return "", fmt.Errorf("invalid Raft member address")
	}
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(host), "."), ".cluster.local"), nil
}
