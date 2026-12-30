package raftops

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// Resolve both pools together. A peer can have an opaque node ID, but
// neither an ID nor a Pod can authorize two membership changes.
type revisionPeers struct {
	blue, green []portopenbao.RaftMember
	leader      string
	blueLeader  bool
}

func (cfg *ExecutorConfig) readPeers(ctx context.Context, client raftConfigurationReader) (revisionPeers, error) {
	config, err := client.ReadRaftConfiguration(ctx)
	if err != nil {
		return revisionPeers{}, fmt.Errorf("failed to read Raft configuration: %w", err)
	}
	return cfg.classifyPeers(config)
}

func (cfg *ExecutorConfig) classifyPeers(config *portopenbao.RaftConfigurationResponse) (revisionPeers, error) {
	if cfg == nil || cfg.GreenRevision == "" || cfg.GreenRevision == cfg.BlueRevision {
		return revisionPeers{}, fmt.Errorf("expected distinct Blue and Green revisions")
	}
	members, err := portopenbao.MembersForService(cfg.ClusterName, cfg.ClusterNamespace, config)
	if err != nil {
		return revisionPeers{}, err
	}
	var peers revisionPeers
	for _, pod := range slices.Sorted(maps.Keys(members)) {
		member := members[pod]
		if member.ID != pod && strings.HasPrefix(member.ID, cfg.ClusterName+"-") {
			return revisionPeers{}, fmt.Errorf("the Raft member ID and address identify different Pods")
		}
		switch {
		case cfg.hasOrdinal(pod, cfg.BlueRevision, cfg.blueReplicaCount()):
			peers.blue = append(peers.blue, member)
			peers.blueLeader = peers.blueLeader || member.Leader
		case cfg.hasOrdinal(pod, cfg.GreenRevision, cfg.ClusterReplicas):
			peers.green = append(peers.green, member)
		case member.Voter:
			return revisionPeers{}, fmt.Errorf("voter %q is outside the accepted Blue and Green pools", pod)
		}
		if member.Leader {
			peers.leader = member.ID
		}
	}
	return peers, nil
}

func (cfg *ExecutorConfig) hasOrdinal(pod, revision string, replicas int32) bool {
	name := cfg.ClusterName
	if revision != "" {
		name += "-" + revision
	}
	ordinal, ok := resourceidentity.StatefulSetPodOrdinal(name, pod)
	return ok && ordinal < int64(replicas)
}

func voterCount(peers []portopenbao.RaftMember) int {
	n := 0
	for _, member := range peers {
		if member.Voter {
			n++
		}
	}
	return n
}

// confirmGreenVoters rechecks the completed promotion before each step-down
// and before the final demotion of Blue.
func (cfg *ExecutorConfig) confirmGreenVoters(ctx context.Context, client raftConfigurationReader) (revisionPeers, error) {
	peers, err := cfg.readPeers(ctx, client)
	if err == nil && voterCount(peers.green) != int(cfg.ClusterReplicas) {
		return revisionPeers{}, fmt.Errorf("waiting for all %d Green voters", cfg.ClusterReplicas)
	}
	return peers, err
}
