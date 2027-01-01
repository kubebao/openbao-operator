package networking

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	maxNetworkGrants   = 1024
	networkGrantPrefix = "v1:"
)

// A normal publication collects the identities of the rules it renders.
// Repair can only intersect the same rendering with an installed set.
// Never persist the intersection as a newly authorized policy.
type policyRules struct {
	owner             types.UID
	installed, grants []string
	err               error
}

func (r *policyRules) result() ([]string, error) {
	if r.err != nil {
		return nil, r.err
	}
	slices.Sort(r.grants)
	grants := slices.Compact(r.grants)
	if len(grants) > maxNetworkGrants {
		return nil, fmt.Errorf("network policies require %d distinct grants, maximum is %d", len(grants), maxNetworkGrants)
	}
	return grants, nil
}

func validateInstalledGrants(grants []string) error {
	if len(grants) > maxNetworkGrants {
		return fmt.Errorf("installed network grants exceed the maximum of %d", maxNetworkGrants)
	}
	for i, grant := range grants {
		digest, ok := strings.CutPrefix(grant, networkGrantPrefix)
		if !ok || len(digest) != sha256.Size*2 || digest != strings.ToLower(digest) || i > 0 && grants[i-1] >= grant {
			return fmt.Errorf("invalid installed network grant at index %d", i)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return fmt.Errorf("invalid installed network grant at index %d: %w", i, err)
		}
	}
	return nil
}

// Hash one complete native rule with its owner, policy role, target and
// direction. Neither a different cluster nor a Job can reuse a server grant.
func (r *policyRules) permit(policy *netv1.NetworkPolicy, rule netv1.NetworkPolicySpec, required bool) bool {
	if r.err != nil {
		return false
	}
	rule.PodSelector, rule.PolicyTypes = policy.Spec.PodSelector, policy.Spec.PolicyTypes
	content, err := json.Marshal(rule)
	if err != nil {
		r.err = fmt.Errorf("encode rule for NetworkPolicy %s: %w", policy.Name, err)
		return false
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%s", r.owner, policy.Name, content))
	id := networkGrantPrefix + hex.EncodeToString(digest[:])
	if r.installed == nil {
		r.grants = append(r.grants, id)
		return true
	}
	_, found := slices.BinarySearch(r.installed, id)
	if required && !found {
		r.err = fmt.Errorf("cannot verify a required route for NetworkPolicy %s against the installed grants", policy.Name)
	}
	return found
}

func (r *policyRules) permitIngress(policy *netv1.NetworkPolicy, rule netv1.NetworkPolicyIngressRule, required bool) bool {
	return r.permit(policy, netv1.NetworkPolicySpec{Ingress: []netv1.NetworkPolicyIngressRule{rule}}, required)
}

func (r *policyRules) allowIngress(policy *netv1.NetworkPolicy, peer netv1.NetworkPolicyPeer, ports ...netv1.NetworkPolicyPort) {
	rule := netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{peer}, Ports: ports}
	if r.permitIngress(policy, rule, true) {
		policy.Spec.Ingress = append(policy.Spec.Ingress, rule)
	}
}

// A pending listener edit must not grant a new port or cut off the
// established API route from the same trusted peer.
func (r *policyRules) trustedIngress(cluster *api.OpenBaoCluster, policy *netv1.NetworkPolicy, peer netv1.NetworkPolicyPeer) {
	rule := netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{peer}, Ports: []netv1.NetworkPolicyPort{tcp(constants.PortAPI)}}
	if !r.permitIngress(policy, rule, false) {
		return
	}
	if port := portworkload.MetricsFor(cluster).ListenerPort; port != 0 {
		listener := netv1.NetworkPolicyIngressRule{From: rule.From, Ports: []netv1.NetworkPolicyPort{tcp(int(port))}}
		if r.permitIngress(policy, listener, false) {
			rule.Ports = append(rule.Ports, listener.Ports...)
		}
	}
	policy.Spec.Ingress = append(policy.Spec.Ingress, rule)
}

func (r *policyRules) allowEgress(policy *netv1.NetworkPolicy, peer netv1.NetworkPolicyPeer, ports ...netv1.NetworkPolicyPort) {
	rule := netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{peer}, Ports: ports}
	if r.permit(policy, netv1.NetworkPolicySpec{Egress: []netv1.NetworkPolicyEgressRule{rule}}, true) {
		policy.Spec.Egress = append(policy.Spec.Egress, rule)
	}
}

func (r *policyRules) extraEgress(policy *netv1.NetworkPolicy, rule netv1.NetworkPolicyEgressRule) {
	if r.permit(policy, netv1.NetworkPolicySpec{Egress: []netv1.NetworkPolicyEgressRule{rule}}, false) {
		policy.Spec.Egress = append(policy.Spec.Egress, rule)
	}
}

// Kubernetes defaults an omitted NetworkPolicy port protocol to TCP.
func effectivePorts(ports []netv1.NetworkPolicyPort) []netv1.NetworkPolicyPort {
	ports = slices.Clone(ports)
	for i := range ports {
		if ports[i].Protocol == nil {
			ports[i].Protocol = ptr.To(corev1.ProtocolTCP)
		}
	}
	return ports
}
