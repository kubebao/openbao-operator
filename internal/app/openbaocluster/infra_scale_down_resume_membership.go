package openbaocluster

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (r *infraReconciler) confirmScaleDownResumeMembership(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	victim string, retained map[string]bool,
) error {
	config, err := r.deps.ScaleDown.Membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("observe membership before scale-down resume: %w", err)
	}
	// Freeze copied values before another port read can mutate its response.
	config = snapshotScaleDownResumeConfiguration(config)
	identity, err := scaleDownResumeMembershipIdentity(config)
	if err != nil {
		return err
	}
	autopilot, err := r.deps.ScaleDown.Membership.ReadRaftAutopilotState(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("observe retained member health before scale-down resume: %w", err)
	}
	if err := validateScaleDownResumeMembership(cluster, config, autopilot, victim, retained); err != nil {
		return err
	}
	confirmedHealth, err := r.deps.ScaleDown.Membership.ReadRaftAutopilotState(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("confirm retained member health before scale-down resume: %w", err)
	}
	confirmedHealth = snapshotScaleDownResumeHealth(confirmedHealth)
	confirmed, err := r.deps.ScaleDown.Membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("confirm membership before scale-down resume: %w", err)
	}
	confirmed = snapshotScaleDownResumeConfiguration(confirmed)
	confirmedIdentity, err := scaleDownResumeMembershipIdentity(confirmed)
	if err != nil {
		return err
	}
	if err := validateScaleDownResumeMembership(cluster, confirmed, confirmedHealth, victim, retained); err != nil {
		return err
	}
	// Zero means unavailable index metadata in OpenBao 2.6.4. Equal values
	// never establish a committed configuration epoch; compare the complete
	// observed identity and reject any change in supplied index metadata.
	if confirmed.Config.Index != config.Config.Index || !maps.Equal(identity, confirmedIdentity) {
		return fmt.Errorf("observed Raft membership changed during scale-down resume")
	}
	return nil
}

type scaleDownResumeMemberIdentity struct {
	host   string
	voter  bool
	leader bool
}

func snapshotScaleDownResumeHealth(health *portopenbao.RaftAutopilotStateResponse) *portopenbao.RaftAutopilotStateResponse {
	if health == nil {
		return nil
	}
	copied := *health
	copied.Servers = maps.Clone(health.Servers)
	return &copied
}

func snapshotScaleDownResumeConfiguration(config *portopenbao.RaftConfigurationResponse) *portopenbao.RaftConfigurationResponse {
	if config == nil {
		return nil
	}
	copied := *config
	copied.Config.Servers = slices.Clone(config.Config.Servers)
	return &copied
}

// Compare copied member values rather than order, response pointer identity, or
// a synthetic epoch. The caller separately validates each full health proof.
func scaleDownResumeMembershipIdentity(config *portopenbao.RaftConfigurationResponse) (map[string]scaleDownResumeMemberIdentity, error) {
	if config == nil || len(config.Config.Servers) == 0 {
		return nil, fmt.Errorf("authenticated Raft configuration is required for scale-down resume")
	}
	identity := make(map[string]scaleDownResumeMemberIdentity, len(config.Config.Servers))
	for _, server := range config.Config.Servers {
		host, err := portopenbao.RaftMemberHost(server.Address)
		if _, duplicate := identity[server.NodeID]; err != nil || server.NodeID == "" || duplicate {
			return nil, fmt.Errorf("ambiguous Raft member identity prevents scale-down resume")
		}
		identity[server.NodeID] = scaleDownResumeMemberIdentity{host: host, voter: server.Voter, leader: server.Leader}
	}
	return identity, nil
}

// A delayed Kubernetes update can hide an acknowledged Raft removal.
// Resolve the exact Pod addresses, including installations with custom IDs.
// Only the highest ordinal may be absent.
func missingLastVoter(cluster *openbaov1alpha1.OpenBaoCluster, config *portopenbao.RaftConfigurationResponse, replicas int32) (bool, error) {
	members, err := scaleDownResumeMembershipIdentity(config)
	if err != nil {
		return false, err
	}
	expected := make(map[string]bool, replicas)
	for i := range replicas {
		expected[portworkload.StableVoterPodName(cluster, i)] = true
	}
	suffix := "." + resourceidentity.HeadlessServiceName(cluster) + "." + cluster.Namespace + ".svc"
	seen := make(map[string]bool, replicas)
	for id, member := range members {
		pod, local := strings.CutSuffix(member.host, suffix)
		if !member.voter && !expected[id] && !expected[pod] {
			continue
		}
		if !local || !member.voter || !expected[pod] || seen[pod] || (expected[id] && id != pod) {
			return false, fmt.Errorf("observed Raft voter identity conflicts with the published workload")
		}
		seen[pod] = true
	}
	if len(seen) == len(expected) {
		return false, nil
	}
	if len(seen)+1 == len(expected) && !seen[portworkload.StableVoterPodName(cluster, replicas-1)] {
		return true, nil
	}
	return false, fmt.Errorf("observed Raft voters do not match the published workload")
}
