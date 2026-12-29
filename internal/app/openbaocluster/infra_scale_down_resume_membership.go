package openbaocluster

import (
	"context"
	"fmt"
	"maps"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func (r *infraReconciler) confirmScaleDownResumeMembership(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	victim string, retained map[string]bool,
) error {
	config, err := r.deps.ScaleDown.Membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("observe membership before scale-down resume: %w", err)
	}
	members, err := portopenbao.MembersByPod(cluster, config)
	if err != nil {
		return err
	}
	index := config.Config.Index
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
	confirmed, err := r.deps.ScaleDown.Membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("confirm membership before scale-down resume: %w", err)
	}
	current, err := portopenbao.MembersByPod(cluster, confirmed)
	if err != nil {
		return err
	}
	// OpenBao 2.6.4 can return zero when no configuration index is
	// available. Equal indices alone cannot prove stable membership.
	if confirmed.Config.Index != index || !maps.Equal(members, current) {
		return fmt.Errorf("observed Raft membership changed during scale-down resume")
	}
	return nil
}

func validateRetainedMembers(
	members portopenbao.RaftMembers, autopilot *portopenbao.RaftAutopilotStateResponse,
	victim string, retained map[string]bool,
) error {
	if autopilot == nil || autopilot.Leader == "" || len(members) != len(retained) {
		return fmt.Errorf("authoritative membership and retained member health are required for scale-down resume")
	}
	for pod, member := range members {
		if member.ID == victim || pod == victim {
			return fmt.Errorf("scale-down victim %s is still present in Raft membership", victim)
		}
		if voter, ok := retained[pod]; !ok || member.Voter != voter {
			return fmt.Errorf("observed Raft role or address conflicts for retained Pod %s", pod)
		}
		health, ok := autopilot.Servers[member.ID]
		host, err := portopenbao.RaftMemberHost(health.Address)
		if !ok || health.ID != member.ID || !health.Healthy || err != nil || host != member.Host ||
			(member.Leader && autopilot.Leader != member.ID) {
			return fmt.Errorf("retained Raft member %s lacks current health or leadership proof", member.ID)
		}
	}
	return nil
}
