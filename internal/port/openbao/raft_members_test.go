package openbao_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestRaftMembersByPod(t *testing.T) {
	t.Parallel()
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns"}}
	const first = "bao-blue-0.bao.ns.svc:8201"
	const second = "https://bao-blue-1.bao.ns.svc.cluster.local:8201"
	leader := bao.RaftServer{NodeID: "first", Address: first, Voter: true, Leader: true}
	follower := bao.RaftServer{NodeID: "second", Address: second, Voter: true}
	reader := bao.RaftServer{NodeID: "reader", Address: "bao-read-0.bao.ns.svc:8201"}
	for _, tt := range []struct {
		name  string
		other bao.RaftServer
	}{
		{"duplicate ID", bao.RaftServer{NodeID: "first", Address: second}},
		{"duplicate Pod", bao.RaftServer{NodeID: "second", Address: "https://bao-blue-0.bao.ns.svc.cluster.local:8201"}},
		{"ID names another Pod", bao.RaftServer{NodeID: "bao-blue-0", Address: second}},
		{"outside the Service", bao.RaftServer{NodeID: "second", Address: "bao-blue-1.bao.other.svc:8201"}},
		{"wrong port", bao.RaftServer{NodeID: "second", Address: "bao-blue-1.bao.ns.svc:8200"}},
		{"two leaders", bao.RaftServer{NodeID: "second", Address: second, Voter: true, Leader: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, pair := range [][]bao.RaftServer{{leader, tt.other}, {tt.other, leader}} {
				_, err := bao.MembersByPod(c, &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: pair}})
				require.Error(t, err)
			}
		})
	}
	reader.Leader = true
	_, err := bao.MembersByPod(c, &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: []bao.RaftServer{reader, follower}}})
	require.Error(t, err)
	reader.Leader = false
	cfg := &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: []bao.RaftServer{reader, follower, leader}}}
	members, err := bao.MembersByPod(c, cfg)
	require.NoError(t, err)
	cfg.Config.Servers[1].NodeID = "other"
	require.Equal(t, bao.RaftMember{ID: "second", Host: "bao-blue-1.bao.ns.svc", Voter: true}, members["bao-blue-1"])
	require.True(t, members.HasVoters("bao-blue", 2))
	require.False(t, members.HasVoters("bao-blue", 1))
	require.False(t, members.HasVoters("bao-blue", 3))
	require.False(t, members.HasVoters("bao", 2))
	members["bao-read-0"] = bao.RaftMember{ID: "bao-blue-2"}
	require.False(t, members.HasVoters("bao-blue", 2), "a reader names the departing voter")
}
