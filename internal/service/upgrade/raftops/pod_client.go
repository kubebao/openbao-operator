package raftops

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	openbaoapi "github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// NewClusterPodClient builds an OpenBao API client targeting a specific cluster pod.
func NewClusterPodClient(
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	caCert []byte,
	clientFactory portopenbao.ClientFactory,
) (portopenbao.ClusterActions, error) {
	if cluster == nil {
		return nil, fmt.Errorf("cluster is required")
	}
	if podName == "" {
		return nil, fmt.Errorf("pod name is required")
	}
	if clientFactory == nil {
		clientFactory = func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
			return openbaoapi.NewClient(config)
		}
	}

	apiClient, err := clientFactory(portopenbao.ClientConfig{
		ClusterKey:    fmt.Sprintf("%s/%s", cluster.Namespace, cluster.Name),
		BaseURL:       fmt.Sprintf("https://%s.%s.%s.svc:%d", podName, cluster.Name, cluster.Namespace, constants.PortAPI),
		CACert:        caCert,
		TLSServerName: portopenbao.ComputeTLSServerName(cluster),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for pod %s: %w", podName, err)
	}
	return apiClient, nil
}
