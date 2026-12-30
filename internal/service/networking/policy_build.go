package networking

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func networkPolicyName(cluster *api.OpenBaoCluster) string {
	return cluster.Name + "-network-policy"
}

func jobNetworkPolicyName(cluster *api.OpenBaoCluster) string {
	return cluster.Name + "-jobs-network-policy"
}

func newPolicy(cluster *api.OpenBaoCluster, name string, labels map[string]string, op metav1.LabelSelectorOperator) *netv1.NetworkPolicy {
	return &netv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "NetworkPolicy", APIVersion: netv1.SchemeGroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster)},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: labels, MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: constants.LabelOpenBaoComponent, Operator: op, Values: []string{"backup", "restore", "upgrade-snapshot"},
			}}},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress},
		},
	}
}

func networkPort(protocol corev1.Protocol, port int) netv1.NetworkPolicyPort {
	return netv1.NetworkPolicyPort{Protocol: &protocol, Port: ptr.To(intstr.FromInt(port))}
}

func tcp(port int) netv1.NetworkPolicyPort {
	return networkPort(corev1.ProtocolTCP, port)
}

func namespacePeer(name string) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{corev1.LabelMetadataName: name},
	}}
}

func cidrPeer(cidr string) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{IPBlock: &netv1.IPBlock{CIDR: cidr}}
}

func operatorPeer(namespace string) netv1.NetworkPolicyPeer {
	peer := namespacePeer(namespace)
	peer.PodSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{constants.LabelAppName: constants.LabelValueAppNameOpenBaoOperator},
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: constants.LabelAppComponent, Operator: metav1.LabelSelectorOpIn, Values: []string{"controller", "provisioner"},
		}},
	}
	return peer
}

type networkPolicies struct {
	workload, jobs *netv1.NetworkPolicy
	grants         []string
}

// Build the same selectors and routes for publication and recovery. Jobs share
// DNS, API and custom egress with servers, but have no inbound traffic.
func buildNetworkPolicies(cluster *api.OpenBaoCluster, info *apiServerInfo, operatorNamespace string,
	installed []string,
) (networkPolicies, error) {
	if info == nil || info.ServiceNetworkCIDR == "" && len(info.EndpointIPs) == 0 {
		return networkPolicies{}, fmt.Errorf("cannot build network policies without Kubernetes API server information")
	}
	network := cluster.Spec.Network
	if network == nil {
		network = &api.NetworkConfig{}
	}
	labels := map[string]string{constants.LabelOpenBaoCluster: cluster.Name}
	workload := newPolicy(cluster, networkPolicyName(cluster), resourceidentity.PodSelectorLabels(cluster), metav1.LabelSelectorOpNotIn)
	jobs := newPolicy(cluster, jobNetworkPolicyName(cluster), labels, metav1.LabelSelectorOpIn)
	peers := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: resourceidentity.PodSelectorLabels(cluster)}}

	rules := policyRules{owner: cluster.UID, installed: installed}
	rules.workloadIngress(cluster, workload, peers, operatorPeer(operatorNamespace), network)
	if err := rules.dnsEgress(workload, jobs, network); err != nil {
		return networkPolicies{}, err
	}
	rules.allowEgress(jobs, peers, tcp(constants.PortAPI))
	if err := rules.apiEgress(workload, jobs, info); err != nil {
		return networkPolicies{}, err
	}
	rules.allowEgress(workload, peers, tcp(constants.PortAPI), tcp(constants.PortCluster))
	if cluster.Spec.Profile == api.ProfileDevelopment && len(network.EgressRules) == 0 {
		// Check the original request before filtering. A pending rule must
		// never implicitly restore the Development HTTPS fallback.
		rules.extraEgress(jobs, netv1.NetworkPolicyEgressRule{
			To:    []netv1.NetworkPolicyPeer{cidrPeer("0.0.0.0/0"), cidrPeer("::/0")},
			Ports: []netv1.NetworkPolicyPort{tcp(443)},
		})
	}
	for _, rule := range network.EgressRules {
		if cluster.Spec.Profile == api.ProfileHardened && !hardenedcontract.EgressRulesExplicit([]netv1.NetworkPolicyEgressRule{rule}) {
			continue
		}
		rule.Ports = effectivePorts(rule.Ports)
		rules.extraEgress(workload, rule)
		rules.extraEgress(jobs, rule)
	}
	grants, err := rules.result()
	if err != nil {
		return networkPolicies{}, err
	}
	return networkPolicies{workload, jobs, grants}, nil
}

func (r *policyRules) workloadIngress(cluster *api.OpenBaoCluster, policy *netv1.NetworkPolicy,
	peers, operator netv1.NetworkPolicyPeer, network *api.NetworkConfig,
) {
	apiPort := tcp(constants.PortAPI)
	r.allowIngress(policy, peers, apiPort, tcp(constants.PortCluster))
	for _, peer := range network.TrustedIngressPeers {
		if cluster.Spec.Profile == api.ProfileHardened && !hardenedcontract.NetworkPolicyPeerExplicit(peer) {
			continue
		}
		r.trustedIngress(cluster, policy, peer)
	}
	r.allowIngress(policy, operator, apiPort)
	backupRestore := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name},
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: constants.LabelOpenBaoComponent, Operator: metav1.LabelSelectorOpIn, Values: []string{"backup", "restore"},
		}},
	}}
	r.allowIngress(policy, backupRestore, apiPort)
	if cluster.Spec.Profile == api.ProfileHardened {
		return
	}
	for _, rule := range network.IngressRules {
		rule.Ports = effectivePorts(rule.Ports)
		if r.permitIngress(policy, rule, false) {
			policy.Spec.Ingress = append(policy.Spec.Ingress, rule)
		}
	}
}

func (r *policyRules) dnsEgress(workload, jobs *netv1.NetworkPolicy, network *api.NetworkConfig) error {
	namespace := strings.TrimSpace(network.DNSNamespace)
	if namespace == "" {
		namespace = "kube-system"
	}
	ports := []netv1.NetworkPolicyPort{networkPort(corev1.ProtocolUDP, 53), tcp(53)}
	r.allowEgress(workload, namespacePeer(namespace), ports...)
	r.allowEgress(jobs, namespacePeer(namespace), ports...)
	for _, ip := range network.DNSEndpointIPs {
		if strings.TrimSpace(ip) == "" {
			continue
		}
		cidr, err := ipToSingleHostCIDR(ip)
		if err != nil {
			return fmt.Errorf("invalid spec.network.dnsEndpointIPs entry %q: %w", ip, err)
		}
		rule := netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{cidrPeer(cidr)}, Ports: ports}
		r.extraEgress(workload, rule)
		r.extraEgress(jobs, rule)
	}
	return nil
}

func (r *policyRules) apiEgress(workload, jobs *netv1.NetworkPolicy, info *apiServerInfo) error {
	beforeWorkload, beforeJobs := len(workload.Spec.Egress), len(jobs.Spec.Egress)
	if info.ServiceNetworkCIDR != "" {
		r.allowEgress(workload, cidrPeer(info.ServiceNetworkCIDR), tcp(443))
		r.allowEgress(jobs, cidrPeer(info.ServiceNetworkCIDR), tcp(443))
	}
	for _, ip := range info.EndpointIPs {
		cidr, err := ipToSingleHostCIDR(ip)
		if err != nil {
			return err
		}
		rule := netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{cidrPeer(cidr)}, Ports: []netv1.NetworkPolicyPort{tcp(6443)}}
		r.extraEgress(workload, rule)
		r.extraEgress(jobs, rule)
	}
	// Some installations have only explicit endpoints. Filtering all of
	// them would isolate the workloads from the Kubernetes API.
	if r.err == nil && (len(workload.Spec.Egress) == beforeWorkload || len(jobs.Spec.Egress) == beforeJobs) {
		return fmt.Errorf("no installed Kubernetes API egress path matches the current configuration")
	}
	return nil
}
