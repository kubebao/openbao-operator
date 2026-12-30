package raftops

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type consensusRepairStub struct {
	config *portopenbao.RaftConfigurationResponse

	promoted []string
	demoted  []string
	removed  []string
}

func (s *consensusRepairStub) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	return s.config, nil
}

func (s *consensusRepairStub) PromoteRaftPeer(_ context.Context, serverID string) error {
	s.promoted = append(s.promoted, serverID)
	for i := range s.config.Config.Servers {
		if s.config.Config.Servers[i].NodeID == serverID {
			s.config.Config.Servers[i].Voter = true
		}
	}
	return nil
}

func (s *consensusRepairStub) DemoteRaftPeer(_ context.Context, serverID string) error {
	s.demoted = append(s.demoted, serverID)
	return nil
}

func (s *consensusRepairStub) RemoveRaftPeer(_ context.Context, id string) error {
	s.removed = append(s.removed, id)
	return nil
}

func repairTestServers(cfg *ExecutorConfig, revision string, voter bool, ordinals ...int32) []portopenbao.RaftServer {
	servers := make([]portopenbao.RaftServer, 0, len(ordinals))
	for _, ordinal := range ordinals {
		pod := RevisionPodName(cfg.ClusterName, revision, ordinal)
		servers = append(servers, portopenbao.RaftServer{
			Address: pod + "." + cfg.ClusterName + "." + cfg.ClusterNamespace + ".svc:8201",
			NodeID:  pod,
			Voter:   voter,
		})
	}
	return servers
}

func TestRepairBlueGreenConsensus_BlueQuorumGuard(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName: "vault", ClusterNamespace: "default",
		ClusterReplicas: 3,
		BlueRevision:    "blue",
		GreenRevision:   "green",
	}

	tests := []struct {
		name          string
		blueOrdinals  []int32
		wantErr       string
		wantPromoted  int
		wantDemotions int
	}{
		{
			name:          "all Blue peers present",
			blueOrdinals:  []int32{0, 1, 2},
			wantPromoted:  3,
			wantDemotions: 3,
		},
		{
			name:          "Blue quorum present",
			blueOrdinals:  []int32{0, 1},
			wantPromoted:  2,
			wantDemotions: 3,
		},
		{
			name:         "Blue below quorum",
			blueOrdinals: []int32{0},
			wantErr:      "1 Blue peers remain in the Raft configuration, need 2 of 3",
		},
		{
			name:         "Blue peers removed",
			blueOrdinals: nil,
			wantErr:      "0 Blue peers remain in the Raft configuration, need 2 of 3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			servers := repairTestServers(cfg, cfg.BlueRevision, false, tt.blueOrdinals...)
			servers = append(servers, repairTestServers(cfg, cfg.GreenRevision, true, 0, 1, 2)...)
			servers[len(servers)-1].Leader = true
			client := &consensusRepairStub{
				config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}},
			}

			err := repairBlueGreenConsensus(context.Background(), logr.Discard(), cfg, client, RetryPolicy{MaxAttempts: 1})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("repairBlueGreenConsensus() error = %v, want containing %q", err, tt.wantErr)
				}
				if len(client.promoted) != 0 || len(client.demoted) != 0 {
					t.Fatalf("membership changed after refusal: promoted=%v demoted=%v", client.promoted, client.demoted)
				}
				return
			}
			if err != nil {
				t.Fatalf("repairBlueGreenConsensus() error = %v", err)
			}
			if len(client.promoted) != tt.wantPromoted {
				t.Fatalf("promoted = %v, want %d Blue peers", client.promoted, tt.wantPromoted)
			}
			if len(client.demoted) != tt.wantDemotions {
				t.Fatalf("demoted = %v, want %d Green peers", client.demoted, tt.wantDemotions)
			}
		})
	}
}

func TestRepairRejectsAmbiguousMembershipBeforeChangingPeers(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", ClusterReplicas: 3, GreenRevision: testGreenRevision}
	for _, tc := range []struct {
		name string
		peer portopenbao.RaftServer
	}{
		{"conflicting pool", portopenbao.RaftServer{NodeID: "vault-1", Address: "vault-green-1.vault.default.svc:8201", Voter: true}},
		{"conflicting ordinal", portopenbao.RaftServer{NodeID: "vault-1", Address: "vault-2.vault.default.svc:8201", Voter: true}},
		{"repeated ID", portopenbao.RaftServer{NodeID: "vault-0", Address: "vault-1.vault.default.svc:8201", Voter: true}},
		{"missing address", portopenbao.RaftServer{NodeID: "vault-1", Voter: true}},
		{"wrong port", portopenbao.RaftServer{NodeID: "vault-1", Address: "vault-1.vault.default.svc:8200", Voter: true}},
		{"repeated Pod", portopenbao.RaftServer{NodeID: "other", Address: "vault-0.vault.default.svc:8201", Voter: true}},
		{"missing ID", portopenbao.RaftServer{Address: "vault-1.vault.default.svc:8201", Voter: true}},
		{"foreign Pod", portopenbao.RaftServer{NodeID: "vault-1", Address: "vault-1.vault.other.svc:8201", Voter: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servers := []portopenbao.RaftServer{{NodeID: "vault-0", Address: "vault-0.vault.default.svc:8201"}, {NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Leader: true, Voter: true}, tc.peer}
			client := &consensusRepairStub{config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}}}
			if err := repairBlueGreenConsensus(t.Context(), logr.Discard(), cfg, client, RetryPolicy{MaxAttempts: 1}); err == nil || len(client.promoted)+len(client.demoted) != 0 {
				t.Fatalf("ambiguous membership: err=%v promoted=%v demoted=%v", err, client.promoted, client.demoted)
			}
			for _, revision := range []string{cfg.GreenRevision, cfg.BlueRevision} {
				require.Error(t, cfg.removePeers(t.Context(), logr.Discard(), revision, client))
			}
			require.Empty(t, client.removed)
		})
	}
}

type changingMembership struct {
	*consensusRepairStub
	reads int
}

func (s *changingMembership) ReadRaftConfiguration(ctx context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	s.reads++
	if s.reads == 3 {
		s.config.Config.Servers[1].Address = "vault-green-1.vault.default.svc:8201"
	}
	return s.consensusRepairStub.ReadRaftConfiguration(ctx)
}

func TestRepairRechecksMembershipBeforeDemotingGreen(t *testing.T) {
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", ClusterReplicas: 3, GreenRevision: testGreenRevision}
	servers := []portopenbao.RaftServer{{NodeID: "vault-0", Address: "vault-0.vault.default.svc:8201"}, {NodeID: "vault-1", Address: "vault-1.vault.default.svc:8201", Voter: true}, {NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Leader: true, Voter: true}}
	client := &changingMembership{consensusRepairStub: &consensusRepairStub{config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}}}}
	require.Error(t, repairBlueGreenConsensus(t.Context(), logr.Discard(), cfg, client, RetryPolicy{MaxAttempts: 1}))
	require.Equal(t, []string{"vault-0"}, client.promoted)
	require.Empty(t, client.demoted)
}

func TestRemoveOnlyDemotedPeers(t *testing.T) {
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", ClusterReplicas: 2, GreenRevision: testGreenRevision}
	for _, target := range []string{cfg.BlueRevision, cfg.GreenRevision} {
		survivor := cfg.GreenRevision
		if target == survivor {
			survivor = cfg.BlueRevision
		}
		t.Run("keeping "+RevisionPodName(cfg.ClusterName, survivor, 0), func(t *testing.T) {
			servers := repairTestServers(cfg, survivor, true, 0, 1)
			servers[0].Leader = true
			servers = append(servers, repairTestServers(cfg, target, false, 0, 1)...)
			servers[2].Address = "https://" + servers[2].NodeID + ".vault.default.svc:8201"
			servers[2].NodeID = "previous-id"
			servers[3].Voter = true
			client := &consensusRepairStub{config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}}}
			require.Error(t, cfg.removePeers(t.Context(), logr.Discard(), target, client))
			require.Empty(t, client.removed)
			servers[3].Voter = false
			servers[0].Leader = false
			require.Error(t, cfg.removePeers(t.Context(), logr.Discard(), target, client))
			require.Empty(t, client.removed)
			servers[0].Leader = true
			require.NoError(t, cfg.removePeers(t.Context(), logr.Discard(), target, client))
			require.Equal(t, []string{"previous-id", servers[3].NodeID}, client.removed)
		})
	}
}
