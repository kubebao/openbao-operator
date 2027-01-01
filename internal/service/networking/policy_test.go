package networking

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestBuildHTTPRoute_DefaultDoesNotSetSectionName(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-httproute-sectionname-default",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled: true,
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name:      "traefik-gateway",
					Namespace: "default",
				},
				Hostname: "bao.example.local",
			},
		},
	}

	route := buildHTTPRoute(cluster)
	if route == nil {
		t.Fatalf("expected non-nil HTTPRoute")
	}
	if len(route.Spec.ParentRefs) != 1 {
		t.Fatalf("expected 1 parentRef, got %d", len(route.Spec.ParentRefs))
	}
	if route.Spec.ParentRefs[0].SectionName != nil {
		t.Fatalf("expected nil sectionName by default, got %q", *route.Spec.ParentRefs[0].SectionName)
	}
}

func TestBuildHTTPRoute_ListenerNameSetsSectionName(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-httproute-sectionname",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled:      true,
				ListenerName: "websecure",
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name:      "traefik-gateway",
					Namespace: "default",
				},
				Hostname: "bao.example.local",
			},
		},
	}

	route := buildHTTPRoute(cluster)
	if route == nil {
		t.Fatalf("expected non-nil HTTPRoute")
	}
	if len(route.Spec.ParentRefs) != 1 {
		t.Fatalf("expected 1 parentRef, got %d", len(route.Spec.ParentRefs))
	}
	if route.Spec.ParentRefs[0].SectionName == nil {
		t.Fatalf("expected sectionName to be set")
	}
	if string(*route.Spec.ParentRefs[0].SectionName) != "websecure" {
		t.Fatalf("expected sectionName %q, got %q", "websecure", *route.Spec.ParentRefs[0].SectionName)
	}
}

func TestBuildTLSRoute_ListenerNameSetsSectionName(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-tlsroute-sectionname",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled:        true,
				TLSPassthrough: true,
				ListenerName:   "websecure",
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name:      "traefik-gateway",
					Namespace: "default",
				},
				Hostname: "bao.example.local",
			},
		},
	}

	route := buildTLSRoute(cluster)
	if route == nil {
		t.Fatalf("expected non-nil TLSRoute")
	}
	if len(route.Spec.ParentRefs) != 1 {
		t.Fatalf("expected 1 parentRef, got %d", len(route.Spec.ParentRefs))
	}
	if route.Spec.ParentRefs[0].SectionName == nil {
		t.Fatalf("expected sectionName to be set")
	}
	if string(*route.Spec.ParentRefs[0].SectionName) != "websecure" {
		t.Fatalf("expected sectionName %q, got %q", "websecure", *route.Spec.ParentRefs[0].SectionName)
	}
}

func TestBuildTLSRoute_ACMEModeTargetsChallengeService(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-tlsroute-acme",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
				Mode:    openbaov1alpha1.TLSModeACME,
				ACME: &openbaov1alpha1.ACMEConfig{
					DirectoryURL: "https://acme-v02.api.letsencrypt.org/directory",
					Domains:      []string{"bao.example.local"},
				},
			},
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled:        true,
				TLSPassthrough: true,
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name:      "traefik-gateway",
					Namespace: "default",
				},
				Hostname: "bao.example.local",
			},
		},
	}

	route := buildTLSRoute(cluster)
	if route == nil {
		t.Fatalf("expected non-nil TLSRoute")
	}

	if len(route.Spec.Rules) != 1 || len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("expected exactly one backendRef, got %+v", route.Spec.Rules)
	}

	backend := route.Spec.Rules[0].BackendRefs[0]
	if string(backend.Name) != resourceidentity.ACMEServiceName(cluster) {
		t.Fatalf("expected ACME backend name %q, got %q", resourceidentity.ACMEServiceName(cluster), backend.Name)
	}
	if backend.Port == nil || *backend.Port != 443 {
		t.Fatalf("expected ACME backend port 443, got %v", backend.Port)
	}
}

func TestGatewayRoutesTargetPublicServiceAPI(t *testing.T) {
	cluster := newMinimalCluster("routes", "default")
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true, Hostname: "bao.example.local",
		GatewayRef: openbaov1alpha1.GatewayReference{Name: "traefik-gateway"},
	}
	want := gatewayv1.BackendObjectReference{Name: "routes-public", Port: ptr.To(gatewayv1.PortNumber(8200))}

	httpRoute := buildHTTPRoute(cluster)
	require.Len(t, httpRoute.Spec.Rules, 1)
	require.Len(t, httpRoute.Spec.Rules[0].BackendRefs, 1)
	require.Equal(t, want, httpRoute.Spec.Rules[0].BackendRefs[0].BackendObjectReference)

	cluster.Spec.Gateway.TLSPassthrough = true
	tlsRoute := buildTLSRoute(cluster)
	require.Len(t, tlsRoute.Spec.Rules, 1)
	require.Len(t, tlsRoute.Spec.Rules[0].BackendRefs, 1)
	require.Equal(t, want, tlsRoute.Spec.Rules[0].BackendRefs[0].BackendObjectReference)
}

func TestBuildHTTPRouteBackends_ServiceSelectorsDefault(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-httproute-default",
			Namespace: "default",
		},
	}

	port := gatewayv1.PortNumber(constants.PortAPI)
	backends := buildHTTPRouteBackends(cluster, port)

	if len(backends) != 1 {
		t.Fatalf("expected 1 backend, got %d", len(backends))
	}

	if string(backends[0].Name) != resourceidentity.PublicServiceName(cluster) {
		t.Fatalf("expected backend name %q, got %q", resourceidentity.PublicServiceName(cluster), backends[0].Name)
	}

	if backends[0].Weight != nil {
		t.Fatalf("expected nil weight for default backend, got %v", *backends[0].Weight)
	}
}

func TestBuildJobNetworkPolicy_DevelopmentDefaultEgressIncludesHTTPS(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dev-job-policy",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.0.0.0/16"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.jobs

	var foundIPv4, foundIPv6 bool
	for _, rule := range policy.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock == nil {
				continue
			}

			switch peer.IPBlock.CIDR {
			case "0.0.0.0/0":
				foundIPv4 = true
			case "::/0":
				foundIPv6 = true
			default:
				continue
			}

			got := map[int32]bool{}
			for _, port := range rule.Ports {
				if port.Port == nil || port.Port.Type != intstr.Int {
					continue
				}
				got[port.Port.IntVal] = true
			}
			if !got[443] {
				t.Fatalf("expected development job NetworkPolicy to allow TCP egress on port 443 for %s", peer.IPBlock.CIDR)
			}
		}
	}
	if !foundIPv4 {
		t.Fatalf("expected development job NetworkPolicy to include an allow-all (0.0.0.0/0) egress rule")
	}
	if !foundIPv6 {
		t.Fatalf("expected development job NetworkPolicy to include an allow-all (::/0) egress rule")
	}
}

func TestBuildBackendTLSPolicy_DefaultOnlyMainService(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tls-policy-default",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
			},
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled: true,
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name: "gateway",
				},
				Hostname: "bao.example.com",
			},
		},
	}

	policy := buildBackendTLSPolicy(cluster)
	if policy == nil {
		t.Fatalf("expected non-nil BackendTLSPolicy")
	}

	if len(policy.Spec.TargetRefs) != 1 {
		t.Fatalf("expected 1 target ref, got %d", len(policy.Spec.TargetRefs))
	}

	if string(policy.Spec.TargetRefs[0].Name) != resourceidentity.PublicServiceName(cluster) {
		t.Fatalf("expected target ref name %q, got %q", resourceidentity.PublicServiceName(cluster), policy.Spec.TargetRefs[0].Name)
	}
}

func TestBuildBackendTLSPolicy_AfterUpgradeCompleteOnlyMainService(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tls-policy-post-upgrade",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
			},
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled: true,
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name: "gateway",
				},
				Hostname: "bao.example.com",
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyRollingUpdate},
	}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})

	policy := buildBackendTLSPolicy(cluster)
	if policy == nil {
		t.Fatalf("expected non-nil BackendTLSPolicy")
	}
	if len(policy.Spec.TargetRefs) != 1 {
		t.Fatalf("expected only the public Service, got %v", policy.Spec.TargetRefs)
	}

	if string(policy.Spec.TargetRefs[0].Name) != resourceidentity.PublicServiceName(cluster) {
		t.Fatalf("expected target ref name %q, got %q", resourceidentity.PublicServiceName(cluster), policy.Spec.TargetRefs[0].Name)
	}
}

func TestBuildNetworkPolicy_DNSNamespace(t *testing.T) {
	tests := []struct {
		name         string
		dnsNamespace string
		want         string
	}{
		{
			name:         "DefaultDNSNamespace",
			dnsNamespace: "",
			want:         "kube-system",
		},
		{
			name:         "CustomDNSNamespace",
			dnsNamespace: "openshift-dns",
			want:         "openshift-dns",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Network: &openbaov1alpha1.NetworkConfig{
						DNSNamespace: tt.dnsNamespace,
					},
				},
			}

			// We need a valid API server info to avoid error
			apiInfo := &apiServerInfo{
				ServiceNetworkCIDR: "10.96.0.0/12",
			}

			policies, err := buildNetworkPolicies(cluster, apiInfo, "openbao-operator-system", nil)
			if err != nil {
				t.Fatalf("buildNetworkPolicies() error: %v", err)
			}
			policy := policies.workload

			found := false
			for _, rule := range policy.Spec.Egress {
				for _, peer := range rule.To {
					if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels != nil {
						if val, ok := peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; ok {
							if val == tt.want {
								found = true
								break
							}
						}
					}
				}
				if found {
					break
				}
			}

			if !found {
				t.Errorf("NetworkPolicy egress rule for DNS namespace %q not found", tt.want)
			}
		})
	}
}

func TestBuildJobNetworkPolicy_DNSNamespace(t *testing.T) {
	tests := []struct {
		name         string
		dnsNamespace string
		want         string
	}{
		{
			name:         "DefaultDNSNamespace",
			dnsNamespace: "",
			want:         "kube-system",
		},
		{
			name:         "CustomDNSNamespace",
			dnsNamespace: "openshift-dns",
			want:         "openshift-dns",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Network: &openbaov1alpha1.NetworkConfig{
						DNSNamespace: tt.dnsNamespace,
					},
				},
			}

			policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.0.0.0/16"}, "openbao-operator-system", nil)
			if err != nil {
				t.Fatalf("buildNetworkPolicies() error: %v", err)
			}
			policy := policies.jobs

			found := false
			for _, rule := range policy.Spec.Egress {
				for _, peer := range rule.To {
					if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels != nil {
						if val, ok := peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; ok {
							if val == tt.want {
								found = true
								break
							}
						}
					}
				}
				if found {
					break
				}
			}

			if !found {
				t.Errorf("Job NetworkPolicy egress rule for DNS namespace %q not found", tt.want)
			}
		})
	}
}

func TestBuildNetworkPolicy_DNSEndpointIPs(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dns-endpoints",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Network: &openbaov1alpha1.NetworkConfig{
				DNSEndpointIPs: []string{"169.254.20.10", "fd00::a"},
			},
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.96.0.0/12"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.workload

	wantCIDRs := map[string]bool{
		"169.254.20.10/32": false,
		"fd00::a/128":      false,
	}
	for _, rule := range policy.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock == nil {
				continue
			}
			if _, ok := wantCIDRs[peer.IPBlock.CIDR]; !ok {
				continue
			}
			gotUDP53 := false
			gotTCP53 := false
			for _, port := range rule.Ports {
				if port.Port == nil || port.Port.Type != intstr.Int || port.Port.IntVal != 53 || port.Protocol == nil {
					continue
				}
				switch *port.Protocol {
				case "UDP":
					gotUDP53 = true
				case "TCP":
					gotTCP53 = true
				}
			}
			if !gotUDP53 || !gotTCP53 {
				t.Fatalf("expected DNS endpoint rule %s to allow both UDP/TCP 53", peer.IPBlock.CIDR)
			}
			wantCIDRs[peer.IPBlock.CIDR] = true
		}
	}

	for cidr, found := range wantCIDRs {
		if !found {
			t.Fatalf("expected NetworkPolicy egress rule for DNS endpoint %s", cidr)
		}
	}
}

func TestBuildJobNetworkPolicy_DNSEndpointIPs(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dns-endpoints-jobs",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Network: &openbaov1alpha1.NetworkConfig{
				DNSEndpointIPs: []string{"169.254.20.10"},
			},
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.0.0.0/16"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.jobs

	found := false
	for _, rule := range policy.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock == nil || peer.IPBlock.CIDR != "169.254.20.10/32" {
				continue
			}
			gotUDP53 := false
			gotTCP53 := false
			for _, port := range rule.Ports {
				if port.Port == nil || port.Port.Type != intstr.Int || port.Port.IntVal != 53 || port.Protocol == nil {
					continue
				}
				switch *port.Protocol {
				case "UDP":
					gotUDP53 = true
				case "TCP":
					gotTCP53 = true
				}
			}
			if !gotUDP53 || !gotTCP53 {
				t.Fatalf("expected job DNS endpoint rule to allow both UDP/TCP 53")
			}
			found = true
		}
	}

	if !found {
		t.Fatal("expected Job NetworkPolicy egress rule for DNS endpoint 169.254.20.10/32")
	}
}

func TestBuildNetworkPolicy_TrustedIngressPeers(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusted-ingress",
			Namespace: "openbao",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Network: &openbaov1alpha1.NetworkConfig{
				TrustedIngressPeers: []networkingv1.NetworkPolicyPeer{
					{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"kubernetes.io/metadata.name": "traefik",
							},
						},
					},
					{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"kubernetes.io/metadata.name": "ingress-system",
							},
						},
						PodSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app.kubernetes.io/name": "traefik",
							},
						},
					},
				},
			},
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.96.0.0/12"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.workload

	var foundNamespaceOnly bool
	var foundNamespaceAndPod bool
	for _, rule := range policy.Spec.Ingress {
		if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != constants.PortAPI {
			continue
		}
		for _, peer := range rule.From {
			if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "" {
				continue
			}
			switch peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] {
			case "traefik":
				if peer.PodSelector == nil {
					foundNamespaceOnly = true
				}
			case "ingress-system":
				if peer.PodSelector != nil && peer.PodSelector.MatchLabels["app.kubernetes.io/name"] == "traefik" {
					foundNamespaceAndPod = true
				}
			}
		}
	}

	if !foundNamespaceOnly {
		t.Fatal("expected trusted ingress namespace peer rule for traefik namespace")
	}
	if !foundNamespaceAndPod {
		t.Fatal("expected trusted ingress peer rule with namespace and pod selector")
	}
}

func TestBuildNetworkPolicy_GatewayDoesNotImplicitlyAllowGatewayNamespace(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gateway-no-implicit-peer",
			Namespace: "openbao",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Gateway: &openbaov1alpha1.GatewayConfig{
				Enabled: true,
				GatewayRef: openbaov1alpha1.GatewayReference{
					Name:      "shared-gateway",
					Namespace: "gateway-system",
				},
				Hostname: "bao.example.com",
			},
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.96.0.0/12"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.workload

	for _, rule := range policy.Spec.Ingress {
		if !networkPolicyRuleAllowsPort(rule.Ports, constants.PortAPI) {
			continue
		}
		for _, peer := range rule.From {
			if peer.NamespaceSelector != nil &&
				peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "gateway-system" &&
				peer.PodSelector == nil {
				t.Fatalf("gateway namespace was implicitly allowed without a trustedIngressPeers entry: %#v", rule)
			}
		}
	}
}

func TestBuildNetworkPolicy_TrustedIngressPeersAllowMetricsListenerPort(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		enabled       *bool
		port          int32
		want          []int32
	}{
		{"all nodes", "AllNodes", nil, 9202, []int32{8200, 9202}},
		{"active", "Active", ptr.To(true), 9202, []int32{8200, 9202}},
		{"new port", "Active", ptr.To(true), 9203, []int32{8200, 9203}},
		{"withdraw", "Active", ptr.To(false), 9202, []int32{8200}},
		{"default", "Active", nil, 9202, []int32{8200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("trusted-metrics", "openbao")
			cluster.Spec.Observability = &openbaov1alpha1.ObservabilityConfig{Metrics: &openbaov1alpha1.MetricsConfig{
				Enabled: true, ScrapeProfile: tc.profile,
				MetricsOnlyListener: &openbaov1alpha1.MetricsOnlyListenerConfig{Enabled: tc.enabled, Port: tc.port},
			}}
			cluster.Spec.Network = &openbaov1alpha1.NetworkConfig{TrustedIngressPeers: []networkingv1.NetworkPolicyPeer{ingressPeer("monitoring")}}
			policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.96.0.0/12"}, "openbao-operator-system", nil)
			require.NoError(t, err)
			var grants [][]int32
			for _, rule := range policies.workload.Spec.Ingress {
				for _, peer := range rule.From {
					if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "monitoring" {
						continue
					}
					require.Len(t, rule.From, 1)
					require.Nil(t, peer.PodSelector)
					require.Nil(t, peer.IPBlock)
					var ports []int32
					for _, port := range rule.Ports {
						require.Equal(t, ptr.To(corev1.ProtocolTCP), port.Protocol)
						require.NotNil(t, port.Port)
						require.Equal(t, intstr.Int, port.Port.Type)
						require.Nil(t, port.EndPort)
						ports = append(ports, port.Port.IntVal)
					}
					grants = append(grants, ports)
				}
			}
			require.Len(t, grants, 1)
			require.ElementsMatch(t, tc.want, grants[0])
		})
	}
}

func TestBuildNetworkPolicy_IngressEnabledDoesNotAllowUnrestrictedAPIIngress(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed-ingress",
			Namespace: "openbao",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Ingress: &openbaov1alpha1.IngressConfig{
				Enabled: true,
				Host:    "bao.example.com",
			},
		},
	}

	policies, err := buildNetworkPolicies(cluster, &apiServerInfo{ServiceNetworkCIDR: "10.96.0.0/12"}, "openbao-operator-system", nil)
	if err != nil {
		t.Fatalf("buildNetworkPolicies() error: %v", err)
	}
	policy := policies.workload

	for i, rule := range policy.Spec.Ingress {
		if !networkPolicyRuleAllowsPort(rule.Ports, constants.PortAPI) {
			continue
		}
		if len(rule.From) == 0 {
			t.Fatalf("ingress rule %d allows API port without source peers: %#v", i, rule)
		}
	}
}

func networkPolicyRuleAllowsPort(ports []networkingv1.NetworkPolicyPort, want int32) bool {
	for _, port := range ports {
		if port.Port != nil && port.Port.IntValue() == int(want) {
			return true
		}
	}
	return false
}
