package openbao_test

import (
	"reflect"
	"slices"
	"testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func ptrToInt32(v int32) *int32 {
	return &v
}

func TestAutopilotInstallationAndStagedVoters(t *testing.T) {
	t.Parallel()
	want := portopenbao.AutopilotConfig{CleanupDeadServers: true, DeadServerLastContactThreshold: "24h", MinQuorum: 3, ServerStabilizationTime: "10s"}
	if got := portopenbao.BootstrapAutopilot(); got != want {
		t.Fatalf("self-init default changed: %+v", got)
	}
	spec := openbaov1alpha1.OpenBaoClusterSpec{Replicas: 1}
	if got := portopenbao.ManagedAutopilot(&spec, 4); got.MinQuorum != 4 || !got.CleanupDeadServers || got.DeadServerLastContactThreshold != "5m" {
		t.Fatalf("staged voters: %+v", got)
	}
	overrides := &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(3)}
	spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: overrides}}
	if got := portopenbao.ManagedAutopilot(&spec, 4); got.MinQuorum != 3 {
		t.Fatalf("quorum override: %+v", got)
	}
	overrides.MinQuorum = nil
	if got := portopenbao.ManagedAutopilot(&spec, 1); got.MinQuorum != 1 || got.CleanupDeadServers {
		t.Fatalf("removed override: %+v", got)
	}
}

func TestBuildAutopilotConfig_EdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		profile       openbaov1alpha1.Profile
		replicas      int32
		configuration *openbaov1alpha1.OpenBaoConfiguration
		wantQuorum    int
		wantCleanup   bool
		wantLogs      int
	}{
		{name: "empty configuration", replicas: 3, configuration: &openbaov1alpha1.OpenBaoConfiguration{}, wantQuorum: 3, wantCleanup: true, wantLogs: 1000},
		{name: "empty raft configuration", replicas: 3, configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{}}, wantQuorum: 3, wantCleanup: true, wantLogs: 1000},
		{name: "unknown profile uses replica count", profile: "unknown", replicas: 5, wantQuorum: 5, wantCleanup: true, wantLogs: 1000},
		{name: "negative replicas use minimum one", replicas: -1, wantQuorum: 1, wantLogs: 1000},
		{name: "hardened zero replicas use minimum three", profile: openbaov1alpha1.ProfileHardened, wantQuorum: 3, wantCleanup: true, wantLogs: 1000},
		{
			name: "zero quorum override uses replica count", replicas: 5, wantQuorum: 5, wantCleanup: true, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(0)}}},
		},
		{
			name: "zero quorum override uses hardened minimum", profile: openbaov1alpha1.ProfileHardened, replicas: 1, wantQuorum: 3, wantCleanup: true, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(0)}}},
		},
		{
			name: "nonzero quorum is not validated here", replicas: 3, wantQuorum: -1, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(-1)}}},
		},
		{
			name: "explicit cleanup true derives minimum quorum for one voter", replicas: 1, wantQuorum: 3, wantCleanup: true, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{CleanupDeadServers: ptrTo(true)}}},
		},
		{
			name: "explicit cleanup true derives minimum quorum for two voters", replicas: 2, wantQuorum: 3, wantCleanup: true, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{CleanupDeadServers: ptrTo(true)}}},
		},
		{
			name: "explicit cleanup true retains larger quorum", replicas: 5, wantQuorum: 5, wantCleanup: true, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{CleanupDeadServers: ptrTo(true)}}},
		},
		{
			name: "explicit cleanup false survives large quorum", replicas: 5, wantQuorum: 5, wantLogs: 1000,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{CleanupDeadServers: ptrTo(false)}}},
		},
		{
			name: "zero trailing logs is an override and empty strings use defaults", replicas: 3, wantQuorum: 3, wantCleanup: true,
			configuration: &openbaov1alpha1.OpenBaoConfiguration{Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{MaxTrailingLogs: ptrToInt32(0)}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Profile: tt.profile, Replicas: tt.replicas, Configuration: tt.configuration,
			}}
			before := cluster.DeepCopy()
			want := portopenbao.AutopilotConfig{
				CleanupDeadServers: tt.wantCleanup, MinQuorum: tt.wantQuorum, MaxTrailingLogs: tt.wantLogs,
				DeadServerLastContactThreshold: "5m", LastContactThreshold: "10s", ServerStabilizationTime: "10s",
			}
			if got := portopenbao.BuildAutopilotConfig(cluster); got != want {
				t.Errorf("BuildAutopilotConfig() = %+v, want %+v", got, want)
			}
			if !reflect.DeepEqual(cluster, before) {
				t.Fatal("BuildAutopilotConfig() mutated the input cluster")
			}
		})
	}
}

func TestRaftPeerRemovalDecisions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		podName         string
		servers         []portopenbao.RaftServer
		nilConfig       bool
		wantServerID    string
		wantPeer        portopenbao.RaftPeerRemovalAction
		wantReadReplica portopenbao.RaftPeerRemovalAction
	}{
		{name: "nil observation", podName: "cluster-2", nilConfig: true},
		{name: "empty membership", podName: "cluster-2"},
		{name: "blank pod name", podName: " \t", servers: []portopenbao.RaftServer{{NodeID: " \t"}}},
		{name: "empty pod name", servers: []portopenbao.RaftServer{{NodeID: ""}}},
		{name: "unmatched pod", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "cluster-0"}}},
		{
			name: "exact node id", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "cluster-2", Address: "unrelated", Voter: true}},
			wantServerID: "cluster-2", wantPeer: portopenbao.RaftPeerRemove, wantReadReplica: portopenbao.RaftPeerRefuseVoter,
		},
		{
			name: "address fallback preserves server id", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "raft-id", Address: "https://cluster-2.cluster.ns.svc:8200"}},
			wantServerID: "raft-id", wantPeer: portopenbao.RaftPeerRemove, wantReadReplica: portopenbao.RaftPeerRemove,
		},
		{
			name: "earlier address match precedes exact id", podName: "cluster-2", servers: []portopenbao.RaftServer{
				{NodeID: "first", Address: "cluster-2.cluster.ns.svc", Leader: true}, {NodeID: "cluster-2", Voter: true},
			},
			wantServerID: "first", wantPeer: portopenbao.RaftPeerStepDown, wantReadReplica: portopenbao.RaftPeerRemove,
		},
		{
			name: "first exact match wins", podName: "cluster-2", servers: []portopenbao.RaftServer{
				{NodeID: "cluster-2", Voter: true}, {NodeID: "cluster-2", Leader: true},
			},
			wantServerID: "cluster-2", wantPeer: portopenbao.RaftPeerRemove, wantReadReplica: portopenbao.RaftPeerRefuseVoter,
		},
		{
			name: "address substring matching is preserved", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "prefixed", Address: "prefix-cluster-2.cluster.ns.svc"}},
			wantServerID: "prefixed", wantPeer: portopenbao.RaftPeerRemove, wantReadReplica: portopenbao.RaftPeerRemove,
		},
		{name: "ordinal prefix is not a match", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "cluster-20", Address: "cluster-20.cluster.ns.svc"}}},
		{name: "nonblank pod name is not trimmed", podName: " cluster-2 ", servers: []portopenbao.RaftServer{{NodeID: "cluster-2", Address: "cluster-2.cluster.ns.svc"}}},
		{
			name: "voter leader is refused for read replica", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "cluster-2", Leader: true, Voter: true}},
			wantServerID: "cluster-2", wantPeer: portopenbao.RaftPeerStepDown, wantReadReplica: portopenbao.RaftPeerRefuseVoter,
		},
		{
			name: "nonvoter leader is removed as read replica", podName: "cluster-2", servers: []portopenbao.RaftServer{{NodeID: "cluster-2", Leader: true}},
			wantServerID: "cluster-2", wantPeer: portopenbao.RaftPeerStepDown, wantReadReplica: portopenbao.RaftPeerRemove,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config, before *portopenbao.RaftConfigurationResponse
			if !tt.nilConfig {
				config = &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: tt.servers, Index: 17}}
				before = &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: slices.Clone(tt.servers), Index: 17}}
			}
			want := portopenbao.RaftPeerRemovalDecision{Action: tt.wantPeer, ServerID: tt.wantServerID}
			if got := portopenbao.DecideRaftPeerRemoval(config, tt.podName); got != want {
				t.Errorf("DecideRaftPeerRemoval() = %+v, want %+v", got, want)
			}
			want.Action = tt.wantReadReplica
			if got := portopenbao.DecideReadReplicaRemoval(config, tt.podName); got != want {
				t.Errorf("DecideReadReplicaRemoval() = %+v, want %+v", got, want)
			}
			if !reflect.DeepEqual(config, before) {
				t.Fatal("peer removal decision mutated the input configuration")
			}
		})
	}
}

func ptrTo(v bool) *bool {
	return &v
}

func TestBuildAutopilotConfig(t *testing.T) {
	// Declare the expected quorum and cleanup independently in each row.
	standard := func(quorum int, cleanup bool) portopenbao.AutopilotConfig {
		return portopenbao.AutopilotConfig{
			MinQuorum: quorum, CleanupDeadServers: cleanup, MaxTrailingLogs: 1000,
			DeadServerLastContactThreshold: "5m", LastContactThreshold: "10s", ServerStabilizationTime: "10s",
		}
	}
	single := standard(1, false)
	stable, dead, contact, logs := single, single, single, single
	stable.ServerStabilizationTime = "30s"
	dead.DeadServerLastContactThreshold = "1m"
	contact.LastContactThreshold = "30s"
	logs.MaxTrailingLogs = 2000

	tests := []struct {
		name     string
		profile  openbaov1alpha1.Profile
		replicas int32
		override *openbaov1alpha1.RaftAutopilotConfig
		want     portopenbao.AutopilotConfig
	}{
		{
			name: "Hardened profile with 3 replicas", profile: openbaov1alpha1.ProfileHardened,
			replicas: 3, want: standard(3, true),
		},
		{
			name: "Hardened profile with 5 replicas", profile: openbaov1alpha1.ProfileHardened,
			replicas: 5, want: standard(5, true),
		},
		{
			name: "Hardened profile with 1 replica (edge case, should still use 3)", profile: openbaov1alpha1.ProfileHardened,
			replicas: 1, want: standard(3, true),
		},
		{
			name: "Development profile with 1 replica", profile: openbaov1alpha1.ProfileDevelopment,
			replicas: 1, want: standard(1, false),
		},
		{
			name: "Development profile with 2 replicas", profile: openbaov1alpha1.ProfileDevelopment,
			replicas: 2, want: standard(2, false),
		},
		{
			name: "Development profile with 3 replicas", profile: openbaov1alpha1.ProfileDevelopment,
			replicas: 3, want: standard(3, true),
		},
		{
			name: "User-provided MinQuorum override (Hardened)", profile: openbaov1alpha1.ProfileHardened, replicas: 3,
			override: &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(5)}, want: standard(5, true),
		},
		{
			name: "User-provided MinQuorum override (Development)", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{MinQuorum: ptrToInt32(2)}, want: standard(2, false),
		},
		{
			name: "User-provided ServerStabilizationTime override", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{ServerStabilizationTime: "30s"}, want: stable,
		},
		{
			name: "User-provided DeadServerLastContactThreshold override", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{DeadServerLastContactThreshold: "1m"}, want: dead,
		},
		{
			name: "User-provided CleanupDeadServers override (disabled)", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{CleanupDeadServers: ptrTo(false)}, want: standard(1, false),
		},
		{
			name: "User-provided LastContactThreshold override", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{LastContactThreshold: "30s"}, want: contact,
		},
		{
			name: "User-provided MaxTrailingLogs override", profile: openbaov1alpha1.ProfileDevelopment, replicas: 1,
			override: &openbaov1alpha1.RaftAutopilotConfig{MaxTrailingLogs: ptrToInt32(2000)}, want: logs,
		},
		{
			name: "All user overrides provided", profile: openbaov1alpha1.ProfileHardened, replicas: 3,
			override: &openbaov1alpha1.RaftAutopilotConfig{
				CleanupDeadServers: ptrTo(false), MinQuorum: ptrToInt32(7), MaxTrailingLogs: ptrToInt32(2000),
				DeadServerLastContactThreshold: "10m", LastContactThreshold: "30s", ServerStabilizationTime: "20s",
			},
			want: portopenbao.AutopilotConfig{
				CleanupDeadServers: false, MinQuorum: 7, MaxTrailingLogs: 2000,
				DeadServerLastContactThreshold: "10m", LastContactThreshold: "30s", ServerStabilizationTime: "20s",
			},
		},
		{
			name: "Development profile with 0 replicas (edge case, should use 1)", profile: openbaov1alpha1.ProfileDevelopment,
			replicas: 0, want: standard(1, false),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := openbaov1alpha1.OpenBaoClusterSpec{Profile: tt.profile, Replicas: tt.replicas}
			if tt.override != nil {
				spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{
					Raft: &openbaov1alpha1.RaftConfig{Autopilot: tt.override},
				}
			}
			cluster := &openbaov1alpha1.OpenBaoCluster{Spec: spec}
			before := cluster.DeepCopy()
			got := portopenbao.BuildAutopilotConfig(cluster)
			if !reflect.DeepEqual(cluster, before) {
				t.Fatal("BuildAutopilotConfig() mutated the input cluster")
			}
			if got != tt.want {
				t.Errorf("BuildAutopilotConfig() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
