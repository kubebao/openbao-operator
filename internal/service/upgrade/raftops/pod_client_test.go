package raftops

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type stubClusterActions struct {
	isLeader  bool
	leaderErr error
}

func (s stubClusterActions) IsSealed(context.Context) (bool, error)    { return false, nil }
func (s stubClusterActions) IsHealthy(context.Context) (bool, error)   { return true, nil }
func (s stubClusterActions) IsLeader(context.Context) (bool, error)    { return s.isLeader, s.leaderErr }
func (s stubClusterActions) StepDownLeader(context.Context) error      { return nil }
func (s stubClusterActions) Snapshot(context.Context, io.Writer) error { return nil }
func (s stubClusterActions) LoginJWT(context.Context, string, string) (string, int, error) {
	return "", 0, nil
}
func (s stubClusterActions) Restore(context.Context, io.Reader, portopenbao.RestoreOptions) error {
	return nil
}

func TestNewClusterPodClient(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-a",
			Namespace: "ns-a",
		},
	}

	var got portopenbao.ClientConfig
	client, err := NewClusterPodClient(
		cluster,
		"cluster-a-0",
		[]byte("ca-cert"),
		func(cfg portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
			got = cfg
			return stubClusterActions{}, nil
		},
		ClusterPodClientOptions{
			ConnectionTimeout:   2 * time.Second,
			RequestTimeout:      3 * time.Second,
			SmartClientDisabled: true,
		},
	)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, "ns-a/cluster-a", got.ClusterKey)
	require.Equal(t, "https://cluster-a-0.cluster-a.ns-a.svc:8200", got.BaseURL)
	require.Equal(t, []byte("ca-cert"), got.CACert)
	require.Equal(t, 2*time.Second, got.ConnectionTimeout)
	require.Equal(t, 3*time.Second, got.RequestTimeout)
	require.True(t, got.SmartClientDisabled)
}

func TestIsClusterPodLeaderDiscardsObservationOnError(t *testing.T) {
	t.Parallel()
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: "ns-a"}}
	interrupted := errors.New("leadership read interrupted")
	factory := func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return stubClusterActions{isLeader: true, leaderErr: interrupted}, nil
	}
	leader, err := IsClusterPodLeader(t.Context(), nil, factory, cluster, "cluster-a-0", ClusterPodClientOptions{})
	require.False(t, leader)
	require.ErrorIs(t, err, interrupted)
	require.ErrorContains(t, err, "failed to check leadership for pod cluster-a-0")
}
