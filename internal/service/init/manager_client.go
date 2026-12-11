package init

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// newOpenBaoClients targets only the verified bootstrap voter's eligible addresses.
func (m *Manager) newOpenBaoClients(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) ([]*openbao.Client, error) {
	if strings.TrimSpace(cluster.Name) == "" || strings.TrimSpace(cluster.Namespace) == "" {
		return nil, fmt.Errorf("cluster name and namespace are required to build OpenBao client")
	}

	addresses := bootstrapPodAddresses(pod)
	if len(addresses) == 0 {
		return nil, operatorerrors.WrapTransientConnection(fmt.Errorf("bootstrap Pod %s has no eligible IP address", pod.Name))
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

	clients := make([]*openbao.Client, 0, len(addresses))
	for _, address := range addresses {
		// The cluster trust bundle supplies the TLS name independently of the dial address.
		baseURL := "https://" + netip.AddrPortFrom(address, constants.PortAPI).String()
		client, err := factory.NewDirect(baseURL)
		if err != nil {
			return nil, fmt.Errorf("failed to create OpenBao client for %s: %w", baseURL, err)
		}
		clients = append(clients, client)
	}
	return clients, nil
}

func bootstrapPodAddresses(pod *corev1.Pod) []netip.Addr {
	candidates := make([]string, 0, 1+len(pod.Status.PodIPs))
	candidates = append(candidates, pod.Status.PodIP)
	for _, address := range pod.Status.PodIPs {
		candidates = append(candidates, address.IP)
	}

	// Kubernetes assigns at most one Pod address per family. Preserve the primary first.
	addresses := make([]netip.Addr, 0, 2)
	for _, candidate := range candidates {
		address, err := netip.ParseAddr(candidate)
		if err != nil || address.Zone() != "" {
			continue
		}
		address = address.Unmap()
		if !address.IsGlobalUnicast() || (len(addresses) > 0 && address.Is4() == addresses[0].Is4()) {
			continue
		}
		addresses = append(addresses, address)
		if len(addresses) == 2 {
			break
		}
	}
	return addresses
}

func (m *Manager) observeBootstrapHealth(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, *portopenbao.HealthStatus, error) {
	clients, err := m.newOpenBaoClients(ctx, cluster, pod)
	if err != nil {
		return nil, nil, err
	}
	return probeBootstrapHealth(ctx, clients, bootstrapHealthTimeout)
}

// probeBootstrapHealth selects an address using read-only requests. The caller
// sends initialization only to the client that answered the health check.
func probeBootstrapHealth(
	ctx context.Context, clients []*openbao.Client, timeout time.Duration,
) (*openbao.Client, *portopenbao.HealthStatus, error) {
	healthCtx, cancelHealth := context.WithTimeout(ctx, timeout)
	defer cancelHealth()
	if len(clients) == 1 {
		health, err := clients[0].Health(healthCtx)
		if err != nil {
			return nil, nil, operatorerrors.WrapTransientConnection(err)
		}
		return clients[0], health, nil
	}
	if len(clients) == 0 {
		return nil, nil, fmt.Errorf("no OpenBao bootstrap addresses to probe")
	}

	type observation struct {
		client *openbao.Client
		health *portopenbao.HealthStatus
		err    error
	}
	observations := make(chan observation, len(clients))
	start := func(client *openbao.Client) {
		go func() {
			health, err := client.Health(healthCtx)
			observations <- observation{client: client, health: health, err: err}
		}()
	}
	start(clients[0])

	// Give the primary a head start, but let either address use the remaining timeout.
	fallback := time.NewTimer(bootstrapAddressFallbackDelay)
	defer fallback.Stop()
	started, finished := 1, 0
	var failures error
	for finished < len(clients) {
		select {
		case <-healthCtx.Done():
			return nil, nil, operatorerrors.WrapTransientConnection(errors.Join(failures, healthCtx.Err()))
		case <-fallback.C:
			if started < len(clients) {
				start(clients[started])
				started++
			}
		case result := <-observations:
			finished++
			if result.err == nil {
				return result.client, result.health, nil
			}
			failures = errors.Join(failures, result.err)
			if started < len(clients) {
				start(clients[started])
				started++
			}
		}
	}
	return nil, nil, operatorerrors.WrapTransientConnection(failures)
}
