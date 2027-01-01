package raftops

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
