package openbaocluster

import (
	"context"
	"fmt"
	"maps"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// Return a copy. A second observation can reuse the first response.
func (r *infraReconciler) scaleDownMembers(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (portopenbao.RaftMembers, uint64, error) {
	if r.deps.ScaleDown.Membership == nil {
		return nil, 0, fmt.Errorf("authenticated membership observation is required to resume scale down")
	}
	config, err := r.deps.ScaleDown.Membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return nil, 0, fmt.Errorf("observe membership before scale-down resume: %w", err)
	}
	members, err := portopenbao.MembersByPod(cluster, config)
	if err != nil {
		return nil, 0, err
	}
	return members, config.Config.Index, nil
}

func (r *infraReconciler) confirmScaleDownResumeMembership(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	victim string, retained map[string]bool,
) error {
	members, index, err := r.scaleDownMembers(ctx, logger, cluster)
	if err != nil {
		return err
	}
	// Bracket two independent health checks with the same membership.
	// Validate each response before another read can change its values.
	for range 2 {
		health, err := r.deps.ScaleDown.Membership.ReadRaftAutopilotState(ctx, logger, cluster)
		if err != nil {
			return fmt.Errorf("observe retained member health before scale-down resume: %w", err)
		}
		if err := validateRetainedMembers(members, health, victim, retained); err != nil {
			return err
		}
	}
	current, confirmed, err := r.scaleDownMembers(ctx, logger, cluster)
	if err != nil {
		return err
	}
	// OpenBao 2.6.4 can return zero when no configuration index is
	// available. Equal indices alone cannot prove stable membership.
	if confirmed != index || !maps.Equal(members, current) {
		return fmt.Errorf("observed Raft membership changed during scale-down resume")
	}
	return nil
}

func validateRetainedMembers(
	members portopenbao.RaftMembers, autopilot *portopenbao.RaftAutopilotStateResponse,
	victim string, retained map[string]bool,
) error {
	if autopilot == nil || len(members) != len(retained) {
		return fmt.Errorf("authoritative membership and retained member health are required for scale-down resume")
	}
	for pod, member := range members {
		if member.ID == victim || pod == victim {
			return fmt.Errorf("scale-down victim %s is still present in Raft membership", victim)
		}
		if voter, ok := retained[pod]; !ok || member.Voter != voter {
			return fmt.Errorf("observed Raft role or address conflicts for retained Pod %s", pod)
		}
		// MembersByPod guarantees one voting leader and nonempty IDs.
		health := autopilot.Servers[member.ID]
		host, err := portopenbao.RaftMemberHost(health.Address)
		if health.ID != member.ID || !health.Healthy || err != nil || host != member.Host ||
			(member.Leader && autopilot.Leader != member.ID) {
			return fmt.Errorf("retained Raft member %s lacks current health or leadership proof", member.ID)
		}
	}
	return nil
}
