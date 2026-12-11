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
)

// newOpenBaoClient targets the verified bootstrap voter using the cluster's client trust contract.
func (m *Manager) newOpenBaoClient(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, error) {
	if strings.TrimSpace(cluster.Name) == "" || strings.TrimSpace(cluster.Namespace) == "" {
		return nil, fmt.Errorf("cluster name and namespace are required to build OpenBao client")
	}

	podIP, err := netip.ParseAddr(pod.Status.PodIP)
	if err != nil || podIP.Zone() != "" {
		return nil, operatorerrors.WrapTransientConnection(fmt.Errorf("bootstrap Pod %s has no valid IP address", pod.Name))
	}
	// Dial the verified Pod's address without resolving the headless Service.
	// The cluster trust bundle still supplies the TLS server name.
	baseURL := "https://" + netip.AddrPortFrom(podIP, constants.PortAPI).String()

	trust, err := openbaotls.ReadClientTrustBundle(ctx, m.clientset, cluster)
	if err != nil {
		return nil, err
	}

	clusterKey := string(cluster.UID)
	factory := m.clientMgr.FactoryFor(clusterKey, trust.CACert, trust.TLSServerName)
	if factory == nil {
		return nil, fmt.Errorf("client manager returned nil factory for cluster %s", clusterKey)
	}

	client, err := factory.NewDirect(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for %s: %w", baseURL, err)
	}

	return client, nil
}
