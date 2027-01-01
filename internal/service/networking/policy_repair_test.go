package networking

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func ingressPeer(namespace string) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{corev1.LabelMetadataName: namespace},
	}}
}

func externalEgress(cidr string) netv1.NetworkPolicyEgressRule {
	return netv1.NetworkPolicyEgressRule{
		To:    []netv1.NetworkPolicyPeer{{IPBlock: &netv1.IPBlock{CIDR: cidr}}},
		Ports: []netv1.NetworkPolicyPort{{Port: ptr.To(intstr.FromInt(443)), Protocol: ptr.To(corev1.ProtocolTCP)}},
	}
}

func networkFixture(t *testing.T) (*Manager, *api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Generation = 1
	cluster.Spec.Profile = api.ProfileDevelopment
	cluster.Status = api.OpenBaoClusterStatus{Initialized: true, CurrentVersion: cluster.Spec.Version,
		AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate}
	cluster.Spec.Network = &api.NetworkConfig{
		APIServerCIDR: "10.0.0.1/32", APIServerEndpointIPs: []string{"192.0.2.1"},
		DNSNamespace: "resolvers", DNSEndpointIPs: []string{"169.254.20.10"},
		TrustedIngressPeers: []netv1.NetworkPolicyPeer{ingressPeer("edge")},
		EgressRules:         []netv1.NetworkPolicyEgressRule{externalEgress("192.0.2.2/32")},
	}
	voters := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, UID: "voters"}}
	voters.Spec.ServiceName = resourceidentity.HeadlessServiceName(cluster)
	voters.Spec.Template.Labels = resourceidentity.VoterPodSelectorLabels(cluster)
	voters.Spec.Template.Labels[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
	voters.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
	require.NoError(t, resourceapply.PrepareOwned(voters, cluster, testScheme))
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster, voters).
		WithStatusSubresource(cluster).WithReturnManagedFields().Build()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(voters), voters))
	return NewManager(c, testScheme, "operators", ""), cluster, voters
}

func establishNetwork(t *testing.T, m *Manager, cluster *api.OpenBaoCluster) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, m.client.Update(ctx, cluster))
	require.NoError(t, m.Reconcile(ctx, logr.Discard(), cluster))
	require.NoError(t, m.client.Status().Update(ctx, cluster))
}

func observedPolicy(t *testing.T, m *Manager, cluster *api.OpenBaoCluster, name string) *netv1.NetworkPolicy {
	t.Helper()
	policy := &netv1.NetworkPolicy{}
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, policy))
	require.True(t, resourceownership.HasManagedControllerOwnerProof(policy, cluster, api.GroupVersion.WithKind("OpenBaoCluster")))
	return policy
}

// Simulate the controller returning after a rejected image and a loss of
// both policies. A new peer must not gain access through the existing route.
func TestRepairInstalledNetworkAfterRejectedImage(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	ctx := t.Context()
	establishNetwork(t, m, cluster)
	main := observedPolicy(t, m, cluster, networkPolicyName(cluster))
	jobs := observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
	for _, obj := range []client.Object{main, jobs, headlessService(cluster)} {
		require.NoError(t, m.client.Delete(ctx, obj))
	}
	cluster.Generation++
	cluster.Spec.Version, cluster.Spec.Image = "2.4.5", "invalid/blocked:2.4.5"
	cluster.Spec.Service = &api.ServiceConfig{Type: corev1.ServiceTypeLoadBalancer}
	network := cluster.Spec.Network
	network.TrustedIngressPeers = append(network.TrustedIngressPeers, ingressPeer("unapproved"))
	network.EgressRules = append(network.EgressRules, externalEgress("192.0.2.3/32"))
	network.APIServerEndpointIPs = append(network.APIServerEndpointIPs, "192.0.2.4")
	network.DNSEndpointIPs = append(network.DNSEndpointIPs, "192.0.2.5")
	require.NoError(t, m.client.Update(ctx, cluster))
	live := &api.OpenBaoCluster{}
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live))
	approved := live.Status.InstalledNetworkGrants()
	require.NotEmpty(t, approved)
	m = NewManager(m.client, testScheme, "operators", "")
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), live))
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(headlessService(live)), &corev1.Service{}))
	err := m.reader.Get(ctx, client.ObjectKey{Namespace: live.Namespace, Name: resourceidentity.PublicServiceName(live)}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))
	require.Equal(t, main.Spec, observedPolicy(t, m, live, main.Name).Spec)
	require.Equal(t, jobs.Spec, observedPolicy(t, m, live, jobs.Name).Spec)
	require.Equal(t, approved, live.Status.InstalledNetworkGrants())
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), live))
	require.Equal(t, approved, live.Status.InstalledNetworkGrants())
}

func deletePolicies(t *testing.T, m *Manager, cluster *api.OpenBaoCluster) {
	t.Helper()
	for _, name := range []string{networkPolicyName(cluster), jobNetworkPolicyName(cluster)} {
		require.NoError(t, m.client.Delete(t.Context(), observedPolicy(t, m, cluster, name)))
	}
}

func requirePolicyAbsent(t *testing.T, m *Manager, cluster *api.OpenBaoCluster, name string) {
	t.Helper()
	err := m.reader.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &netv1.NetworkPolicy{})
	require.True(t, apierrors.IsNotFound(err), "expected absent NetworkPolicy %s, got %v", name, err)
}

func TestRepairRetainsOnlyCurrentNetworkGrants(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	ctx := t.Context()
	cluster.Spec.Network.TrustedIngressPeers = append(cluster.Spec.Network.TrustedIngressPeers, ingressPeer("withdrawn"))
	cluster.Spec.Observability = &api.ObservabilityConfig{Metrics: &api.MetricsConfig{
		Enabled: true, ScrapeProfile: metricsScrapeProfileAllNode,
		MetricsOnlyListener: &api.MetricsOnlyListenerConfig{Port: 9202},
	}}
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	grants := cluster.Status.InstalledNetworkGrants()
	cluster.Generation++
	cluster.Spec.Network.TrustedIngressPeers = []netv1.NetworkPolicyPeer{ingressPeer("edge"), ingressPeer("new")}
	cluster.Spec.Observability.Metrics.MetricsOnlyListener.Port = 9203
	cluster.Spec.Network.EgressRules = nil
	cluster.Spec.Network.APIServerEndpointIPs = nil
	cluster.Spec.Network.DNSEndpointIPs = nil
	require.NoError(t, m.client.Update(ctx, cluster))
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
	main := observedPolicy(t, m, cluster, networkPolicyName(cluster))
	jobs := observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
	require.Len(t, main.Spec.Ingress, 4)
	require.Contains(t, main.Spec.Ingress, netv1.NetworkPolicyIngressRule{
		From:  []netv1.NetworkPolicyPeer{ingressPeer("edge")},
		Ports: []netv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt(8200))}},
	})
	require.Empty(t, jobs.Spec.Ingress)
	for _, p := range []*netv1.NetworkPolicy{main, jobs} {
		// Only DNS, the API VIP and trusted OpenBao traffic remain.
		require.Len(t, p.Spec.Egress, 3)
		require.Contains(t, p.Spec.Egress, externalEgress("10.0.0.1/32"))
		require.Equal(t, []netv1.NetworkPolicyPeer{ingressPeer("resolvers")}, p.Spec.Egress[0].To)
	}
	require.Equal(t, grants, cluster.Status.InstalledNetworkGrants())
}

func TestJobHTTPSRequiresCurrentAndInstalledPermission(t *testing.T) {
	for _, tc := range []struct {
		name              string
		original, pending api.Profile
		explicit, allow   bool
	}{
		{"existing Development fallback", api.ProfileDevelopment, api.ProfileDevelopment, false, true},
		{"first explicit destination", api.ProfileDevelopment, api.ProfileDevelopment, true, false},
		{"Hardened cancels fallback", api.ProfileDevelopment, api.ProfileHardened, false, false},
		{"Development cannot grant fallback", api.ProfileHardened, api.ProfileDevelopment, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, _ := networkFixture(t)
			cluster.Spec.Profile = tc.original
			cluster.Spec.Network.EgressRules = nil
			establishNetwork(t, m, cluster)
			deletePolicies(t, m, cluster)
			cluster.Spec.Profile = tc.pending
			if tc.explicit {
				cluster.Spec.Network.EgressRules = []netv1.NetworkPolicyEgressRule{externalEgress("192.0.2.9/32")}
			}
			cluster.Generation++
			require.NoError(t, m.client.Update(t.Context(), cluster))
			require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
			jobs := observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
			https := externalEgress("0.0.0.0/0")
			https.To = append(https.To, netv1.NetworkPolicyPeer{IPBlock: &netv1.IPBlock{CIDR: "::/0"}})
			require.Equal(t, tc.allow, slices.ContainsFunc(jobs.Spec.Egress, func(rule netv1.NetworkPolicyEgressRule) bool {
				return equality.Semantic.DeepEqual(rule, https)
			}))
			require.NotContains(t, jobs.Spec.Egress, externalEgress("192.0.2.9/32"))
		})
	}
}

func TestInstalledNetworkProofRequiresBothObservedPolicies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		observe func(*netv1.NetworkPolicy) error
	}{
		{"read failed", func(*netv1.NetworkPolicy) error { return io.ErrUnexpectedEOF }},
		{"admission changed grants", func(p *netv1.NetworkPolicy) error { p.Spec.Egress = nil; return nil }},
		{"foreign controller", func(p *netv1.NetworkPolicy) error { p.OwnerReferences[0].UID = foreignOwnerUID; return nil }},
		{"incomplete owner", func(p *netv1.NetworkPolicy) error { p.Annotations = nil; return nil }},
		{"terminating", func(p *netv1.NetworkPolicy) error { p.DeletionTimestamp = ptr.To(metav1.Now()); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, _ := networkFixture(t)
			establishNetwork(t, m, cluster)
			before := cluster.Status.InstalledNetworkGrants()
			cluster.Spec.Network.EgressRules = nil
			cluster.Generation++
			require.NoError(t, m.client.Update(t.Context(), cluster))
			observations := 0
			m.reader = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if p, ok := obj.(*netv1.NetworkPolicy); ok && key.Name == jobNetworkPolicyName(cluster) {
						observations++
						if observations == 2 {
							return tc.observe(p)
						}
					}
					return nil
				},
			})
			require.Error(t, m.Reconcile(t.Context(), logr.Discard(), cluster))
			require.Equal(t, 2, observations)
			require.Equal(t, before, cluster.Status.InstalledNetworkGrants())
		})
	}
}

func TestInstalledNetworkProofCanonicalAndBounded(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	cluster.Spec.Network.EgressRules[0].Ports[0].Protocol = nil
	establishNetwork(t, m, cluster)
	original := cluster.Status.InstalledNetworkGrants()
	require.NotEmpty(t, original)
	for i, grant := range original {
		require.Regexp(t, "^v1:[0-9a-f]{64}$", grant)
		if i > 0 {
			require.Less(t, original[i-1], grant)
		}
	}
	// The API server defaults an omitted protocol. A duplicate route must
	// also leave the grant set unchanged.
	network := cluster.Spec.Network
	network.EgressRules = append(network.EgressRules, externalEgress("192.0.2.2/32"))
	pair, err := m.resolvePolicies(t.Context(), logr.Discard(), cluster, nil)
	require.NoError(t, err)
	require.Equal(t, original, pair.grants)
	require.Nil(t, network.EgressRules[0].Ports[0].Protocol)
	for i := 0; i < 1024-len(original); i++ {
		network.TrustedIngressPeers = append(network.TrustedIngressPeers, ingressPeer(fmt.Sprintf("edge-%d", i)))
	}
	pair, err = m.resolvePolicies(t.Context(), logr.Discard(), cluster, nil)
	require.NoError(t, err)
	require.Len(t, pair.grants, 1024)
	network.TrustedIngressPeers = append(network.TrustedIngressPeers, ingressPeer("overflow"))
	require.ErrorContains(t, m.Reconcile(t.Context(), logr.Discard(), cluster), "maximum is 1024")
	require.Equal(t, original, cluster.Status.InstalledNetworkGrants())
	require.Len(t, observedPolicy(t, m, cluster, networkPolicyName(cluster)).Spec.Ingress, 4)
}

func TestMissingNetworkEvidenceDoesNotPreventDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"malformed digest", func(c *api.OpenBaoCluster) {
			c.Status.SetInstalledNetworkGrants([]string{"v1:" + strings.Repeat("x", 64)})
		}},
		{"unknown format", func(c *api.OpenBaoCluster) {
			c.Status.SetInstalledNetworkGrants([]string{"v2:" + strings.Repeat("a", 64)})
		}},
		{"truncated set", func(c *api.OpenBaoCluster) { c.Status.SetInstalledNetworkGrants(c.Status.InstalledNetworkGrants()[:1]) }},
		{"DNS replacement", func(c *api.OpenBaoCluster) { c.Spec.Network.DNSNamespace = "not-approved" }},
		{"Kubernetes API replacement", func(c *api.OpenBaoCluster) { c.Spec.Network.APIServerCIDR = "192.0.2.128/25" }},
		{"invalid discovery", func(c *api.OpenBaoCluster) { c.Spec.Network.APIServerCIDR = "invalid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, _ := networkFixture(t)
			establishNetwork(t, m, cluster)
			deletePolicies(t, m, cluster)
			service := headlessService(cluster)
			require.NoError(t, m.client.Delete(ctx, service))
			tc.change(cluster)
			status := cluster.Status.DeepCopy()
			cluster.Generation++
			require.NoError(t, m.client.Update(ctx, cluster))
			cluster.Status = *status
			require.NoError(t, m.client.Status().Update(ctx, cluster))
			require.Error(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(service), service))
			require.Equal(t, corev1.ClusterIPNone, service.Spec.ClusterIP)
			requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
			requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
		})
	}
}

func TestRepairNeedsAnAcceptedKubernetesAPIPath(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	m, cluster, _ := networkFixture(t)
	cluster.Spec.Network.APIServerCIDR = ""
	require.NoError(t, m.client.Create(t.Context(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
	}))
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	cluster.Generation++
	cluster.Spec.Network.APIServerEndpointIPs = []string{"192.0.2.19"}
	require.NoError(t, m.client.Update(t.Context(), cluster))
	require.ErrorContains(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster), "Kubernetes API")
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
}

func TestRepairUsesOneAPIServerObservation(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	m, cluster, _ := networkFixture(t)
	cluster.Spec.Network.APIServerCIDR = ""
	require.NoError(t, m.client.Create(t.Context(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
	}))
	reads := 0
	m.reader = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Namespace == "default" && key.Name == "kubernetes" {
				reads++
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	establishNetwork(t, m, cluster)
	require.Equal(t, 1, reads)
	deletePolicies(t, m, cluster)
	require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
	require.Equal(t, 2, reads)
	require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
	require.Equal(t, 2, reads)
}
