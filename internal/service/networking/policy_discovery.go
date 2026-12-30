package networking

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// apiServerInfo contains detected information about the Kubernetes API server
// for use in NetworkPolicy IPBlock rules.
type apiServerInfo struct {
	// ServiceNetworkCIDR is a single-host CIDR that represents the `kubernetes`
	// Service ClusterIP (e.g., "10.43.0.1/32" or "fd00::1/128").
	// This allows least-privilege access to the in-cluster API service VIP on port 443.
	ServiceNetworkCIDR string
	// EndpointIPs are optional explicit API server endpoint IPs (e.g., control plane node IPs)
	// to allow direct access to the API server on port 6443 in locked-down environments.
	EndpointIPs []string
}

func ipToSingleHostCIDR(ip string) (string, error) {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return "", fmt.Errorf("invalid IP address %q", ip)
	}
	if parsed.To4() != nil {
		return parsed.String() + "/32", nil
	}
	return parsed.String() + "/128", nil
}

func kubernetesServiceIPCIDRFromEnv() (string, bool) {
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	if host == "" {
		return "", false
	}
	cidr, err := ipToSingleHostCIDR(host)
	if err != nil {
		return "", false
	}
	return cidr, true
}

// detectAPIServerInfo resolves the API Service VIP once for both policies.
// Direct control plane endpoints are always configured by the administrator.
func (m *Manager) detectAPIServerInfo(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*apiServerInfo, error) {
	network := cluster.Spec.Network
	if network == nil {
		network = &openbaov1alpha1.NetworkConfig{}
	}
	info := &apiServerInfo{}
	for _, rawIP := range network.APIServerEndpointIPs {
		ip := strings.TrimSpace(rawIP)
		if ip == "" {
			continue
		}
		parsed := net.ParseIP(ip)
		if parsed == nil {
			return nil, fmt.Errorf("invalid spec.network.apiServerEndpointIPs entry %q: must be an IP address", rawIP)
		}
		info.EndpointIPs = append(info.EndpointIPs, parsed.String())
	}
	if len(info.EndpointIPs) > 0 {
		logger.V(1).Info("Using manually configured API server endpoint IPs", "ips", info.EndpointIPs)
	}
	cidr, err := m.apiServiceCIDR(ctx, logger, strings.TrimSpace(network.APIServerCIDR))
	if err != nil {
		return nil, err
	}
	info.ServiceNetworkCIDR = cidr
	return info, nil
}

func (m *Manager) apiServiceCIDR(ctx context.Context, logger logr.Logger, configured string) (string, error) {
	if configured != "" {
		_, network, err := net.ParseCIDR(configured)
		if err != nil {
			return "", fmt.Errorf("invalid spec.network.apiServerCIDR %q: %w", configured, err)
		}
		cidr := network.String()
		logger.V(1).Info("Using manually configured API server CIDR", "cidr", cidr)
		if cidr != configured {
			logger.V(1).Info("Normalized API server CIDR", "original", configured, "normalized", cidr)
		}
		return cidr, nil
	}

	// Namespace-scoped controllers cannot read the default namespace.
	if cidr, ok := kubernetesServiceIPCIDRFromEnv(); ok {
		logger.V(1).Info("Using kubernetes Service IP CIDR from environment", "cidr", cidr)
		return cidr, nil
	}
	reader := m.reader
	if reader == nil {
		reader = m.client
	}
	cidr, err := newAPIServerDiscovery(reader).DiscoverServiceNetworkCIDR(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to detect kubernetes Service IP CIDR (env KUBERNETES_SERVICE_HOST missing/unusable): %w. "+
			"Consider configuring spec.network.apiServerCIDR as a fallback", err)
	}
	if cidr != "" {
		logger.V(1).Info("Detected kubernetes service IP CIDR", "cidr", cidr)
	}
	return cidr, nil
}
