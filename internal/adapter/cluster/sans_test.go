package cluster

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestComputeRequiredDNSSANs_RetainedVoters(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns"}}
	cluster.Spec.Replicas = 1
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
	want := []string{"bao-promoted-0.bao.ns.svc", "bao-promoted-0.bao.ns.svc.cluster.local"}
	require.ElementsMatch(t, want, ComputeRequiredDNSSANs(cluster))

	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: "stale", GreenRevision: "other"}
	require.ElementsMatch(t, want, ComputeRequiredDNSSANs(cluster))
}

func TestComputeRequiredDNSSANs_NoBlueGreen(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
		},
	}

	dnsNames := ComputeRequiredDNSSANs(cluster)
	if len(dnsNames) != 0 {
		t.Errorf("Expected no DNS names for cluster without Blue/Green status, got %d", len(dnsNames))
	}
}

func TestComputeRequiredDNSSANs_BlueRevisionOnly(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				BlueRevision: "abc123",
			},
		},
	}

	require.ElementsMatch(t, []string{
		"test-cluster-abc123-0.test-cluster.default.svc",
		"test-cluster-abc123-0.test-cluster.default.svc.cluster.local",
		"test-cluster-abc123-1.test-cluster.default.svc",
		"test-cluster-abc123-1.test-cluster.default.svc.cluster.local",
		"test-cluster-abc123-2.test-cluster.default.svc",
		"test-cluster-abc123-2.test-cluster.default.svc.cluster.local",
	}, ComputeRequiredDNSSANs(cluster))
}

func TestComputeRequiredDNSSANs_BothRevisions(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "production",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 2,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				BlueRevision:  "blue-rev",
				GreenRevision: "green-rev",
			},
		},
	}

	blue := []string{
		"test-cluster-blue-rev-0.test-cluster.production.svc",
		"test-cluster-blue-rev-0.test-cluster.production.svc.cluster.local",
		"test-cluster-blue-rev-1.test-cluster.production.svc",
		"test-cluster-blue-rev-1.test-cluster.production.svc.cluster.local",
	}
	green := []string{
		"test-cluster-green-rev-0.test-cluster.production.svc",
		"test-cluster-green-rev-0.test-cluster.production.svc.cluster.local",
		"test-cluster-green-rev-1.test-cluster.production.svc",
		"test-cluster-green-rev-1.test-cluster.production.svc.cluster.local",
	}
	both := slices.Concat(blue, green)
	require.ElementsMatch(t, both, ComputeRequiredDNSSANs(cluster))

	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	cluster.Status.BlueGreen.BlueReplicas, cluster.Status.BlueGreen.GreenReplicas = 2, 2
	cluster.Spec.Replicas = 1
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "green-rev"})
	require.ElementsMatch(t, both, ComputeRequiredDNSSANs(cluster))

	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = nil
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{Inputs: &openbaov1alpha1.RollingUpgradeInputs{Replicas: 2}}
	require.ElementsMatch(t, green, ComputeRequiredDNSSANs(cluster))
	cluster.Status.Upgrade = nil
	require.ElementsMatch(t, green[:2], ComputeRequiredDNSSANs(cluster))
}

func TestComputeRequiredDNSSANs_EmptyRevisions(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				BlueRevision:  "",
				GreenRevision: "",
			},
		},
	}

	dnsNames := ComputeRequiredDNSSANs(cluster)
	if len(dnsNames) != 0 {
		t.Errorf("Expected no DNS names when revisions are empty, got %d", len(dnsNames))
	}
}

func TestComputeRequiredDNSSANs_NilCluster(t *testing.T) {
	dnsNames := ComputeRequiredDNSSANs(nil)
	if dnsNames != nil {
		t.Errorf("Expected nil for nil cluster, got %v", dnsNames)
	}
}

func TestComputeRequiredDNSSANs_IncludesReadReplicaPodsAndService(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
				Service: &openbaov1alpha1.ReadReplicaServiceConfig{
					Enabled: true,
				},
			},
		},
	}

	dnsNames := ComputeRequiredDNSSANs(cluster)
	expectedDNS := map[string]bool{
		"test-cluster-read-0.test-cluster.default.svc":               false,
		"test-cluster-read-0.test-cluster.default.svc.cluster.local": false,
		"test-cluster-read-1.test-cluster.default.svc":               false,
		"test-cluster-read-1.test-cluster.default.svc.cluster.local": false,
		"test-cluster-read.default.svc":                              false,
		"test-cluster-read.default.svc.cluster.local":                false,
	}

	for _, dnsName := range dnsNames {
		if _, ok := expectedDNS[dnsName]; ok {
			expectedDNS[dnsName] = true
		}
	}

	for dnsName, found := range expectedDNS {
		if !found {
			t.Errorf("Expected DNS name %q not found in results", dnsName)
		}
	}
}
