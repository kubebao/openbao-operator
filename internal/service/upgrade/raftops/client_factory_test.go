package raftops

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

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
