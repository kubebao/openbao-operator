package raftops

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type stubClusterActions struct{}

func (s stubClusterActions) IsSealed(context.Context) (bool, error)    { return false, nil }
func (s stubClusterActions) IsHealthy(context.Context) (bool, error)   { return true, nil }
func (s stubClusterActions) IsLeader(context.Context) (bool, error)    { return false, nil }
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
		Spec: openbaov1alpha1.OpenBaoClusterSpec{TLS: openbaov1alpha1.TLSConfig{Enabled: true}},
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
	)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, "ns-a/cluster-a", got.ClusterKey)
	require.Equal(t, "https://cluster-a-0.cluster-a.ns-a.svc:8200", got.BaseURL)
	require.Equal(t, []byte("ca-cert"), got.CACert)
	require.Equal(t, "openbao-cluster-cluster-a.local", got.TLSServerName)
	require.Zero(t, got.ConnectionTimeout)
	require.Zero(t, got.RequestTimeout)
	require.False(t, got.SmartClientDisabled)
}

func TestNewClusterPodClientDefaultFactory(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: "ns-a"},
	}

	client, err := NewClusterPodClient(cluster, "cluster-a-0", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, client)

	client, err = NewClusterPodClient(cluster, "cluster-a-0", []byte("invalid CA"), nil)
	require.EqualError(t, err, "failed to create OpenBao client for pod cluster-a-0: failed to parse CA certificate")
	require.Nil(t, client)
}

func FuzzClusterPodClientURL(f *testing.F) {
	f.Add("ns1", "svc1", "p1")
	f.Add("ns1", "c1", "p1")
	f.Add("default", "mycluster", "mycluster-0")
	f.Add("security", "prod-bao", "prod-bao-2")
	f.Add("vault-system", "my-openbao-cluster", "my-openbao-cluster-1")
	f.Add("default", "cluster-internal", "cluster-0")
	f.Add("default", "cluster-internal", "")

	f.Fuzz(func(t *testing.T, namespace, name, podName string) {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		}
		var got string
		_, err := NewClusterPodClient(cluster, podName, nil, func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
			got = config.BaseURL
			return stubClusterActions{}, nil
		})
		if podName == "" {
			require.EqualError(t, err, "pod name is required")
			require.Empty(t, got)
			return
		}
		require.NoError(t, err)
		require.Equal(t, "https://"+podName+"."+name+"."+namespace+".svc:8200", got)
	})
}
