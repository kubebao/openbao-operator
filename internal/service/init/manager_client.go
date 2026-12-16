package init

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func isUnrevisionedBootstrapPod(cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.Pod) bool {
	return pod.Name == cluster.Name+"-0"
}

// newOpenBaoClient uses the verified first voter's DNS name and the cluster's TLS identity.
func (m *Manager) newOpenBaoClient(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, error) {
	if strings.TrimSpace(cluster.Name) == "" || strings.TrimSpace(cluster.Namespace) == "" {
		return nil, fmt.Errorf("cluster name and namespace are required to build OpenBao client")
	}
	if pod.Name != portworkload.StableVoterPodName(cluster, 0) || pod.Namespace != cluster.Namespace {
		return nil, fmt.Errorf("bootstrap HTTPS requires the first voter")
	}

	trust, err := openbaotls.ReadClientTrustBundle(ctx, m.clientset, cluster)
	if err != nil {
		return nil, err
	}

	clusterKey := string(cluster.UID)
	factory := m.clientMgr.FactoryFor(clusterKey, trust.CACert, trust.TLSServerName)
	if factory == nil {
		return nil, fmt.Errorf("client manager returned nil factory for cluster %s", clusterKey)
	}

	baseURL := fmt.Sprintf("https://%s.%s.%s.svc:%d", pod.Name, cluster.Name, cluster.Namespace, constants.PortAPI)
	client, err := factory.NewWithoutRedirects(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for %s: %w", baseURL, err)
	}
	return client, nil
}

func bootstrapPodIPs(status corev1.PodStatus) ([]netip.Addr, error) {
	ips := status.PodIPs
	if len(ips) == 0 {
		ips = []corev1.PodIP{{IP: status.PodIP}}
	}
	if len(ips) > 2 || ips[0].IP != status.PodIP {
		return nil, fmt.Errorf("inconsistent bootstrap voter addresses")
	}
	addresses := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		addr, err := netip.ParseAddr(ip.IP)
		if err != nil || addr.Zone() != "" || !addr.IsGlobalUnicast() {
			return nil, fmt.Errorf("missing or invalid bootstrap voter address")
		}
		addr = addr.Unmap()
		if len(addresses) != 0 && addr.Is4() == addresses[0].Is4() {
			return nil, fmt.Errorf("duplicate bootstrap voter address family")
		}
		addresses = append(addresses, addr)
	}
	return addresses, nil
}

func (m *Manager) confirmSelfInitHealth(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
	observe func(context.Context, []netip.Addr) (*portopenbao.HealthStatus, error),
) (bool, error) {
	addresses, err := bootstrapPodIPs(pod.Status)
	if err != nil {
		return false, err
	}
	healthCtx, cancel := context.WithTimeout(ctx, bootstrapHealthTimeout)
	defer cancel()
	health, err := observe(healthCtx, addresses)
	if err != nil || health == nil || !health.Initialized || health.Sealed {
		return false, err
	}

	// A replacement can reuse both the DNS name and IP. Recheck ownership
	// and discard the response if the Pod changed during the request.
	current, err := m.findBootstrapPod(healthCtx, cluster)
	if err != nil {
		return false, err
	}
	return current != nil && current.UID == pod.UID && current.ResourceVersion == pod.ResourceVersion, nil
}

func (m *Manager) prepareOperatorInit(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, *portopenbao.HealthStatus, error) {
	if !isUnrevisionedBootstrapPod(cluster, pod) {
		return nil, nil, operatorerrors.WrapTransientConnection(fmt.Errorf("operator initialization requires an unrevisioned voter"))
	}
	client, err := m.newOpenBaoClient(ctx, cluster, pod)
	if err != nil {
		return nil, nil, err
	}

	healthCtx, cancel := context.WithTimeout(ctx, bootstrapHealthTimeout)
	defer cancel()
	health, err := client.BootstrapHealth(healthCtx)
	if err != nil {
		return nil, nil, operatorerrors.WrapTransientConnection(err)
	}
	return client, health, nil
}
