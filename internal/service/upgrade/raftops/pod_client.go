package raftops

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ClusterPodClientOptions tunes controller-side OpenBao pod client behavior.
type ClusterPodClientOptions struct {
	ConnectionTimeout   time.Duration
	RequestTimeout      time.Duration
	SmartClientDisabled bool
}

// ReadClusterPodVersion reads the full version from the selected Pod. A
// redirect could return another server's version during a mixed rollout.
func ReadClusterPodVersion(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
) (string, error) {
	ca, err := openbaotls.LoadClusterTrustBundle(ctx, reader, cluster)
	if err != nil {
		return "", fmt.Errorf("load trust bundle for %s: %w", podName, err)
	}
	manager := openbao.NewClientManager(portopenbao.ClientConfig{
		ConnectionTimeout:   2 * time.Second,
		RequestTimeout:      2 * time.Second,
		SmartClientDisabled: true,
	})
	defer manager.Close()
	factory := manager.FactoryFor(string(cluster.UID), ca, portopenbao.ComputeTLSServerName(cluster))
	pod, err := factory.NewWithoutRedirects(ClusterPodURL(cluster, podName))
	if err != nil {
		return "", fmt.Errorf("create health client for %s: %w", podName, err)
	}
	health, err := pod.Health(ctx)
	if err != nil {
		return "", fmt.Errorf("read health for %s: %w", podName, err)
	}
	return health.Version, nil
}

// NewClusterPodClient builds an OpenBao API client targeting a specific cluster pod.
func NewClusterPodClient(
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	caCert []byte,
	clientFactory OpenBaoClientFactory,
	opts ClusterPodClientOptions,
) (portopenbao.ClusterActions, error) {
	if cluster == nil {
		return nil, fmt.Errorf("cluster is required")
	}
	if podName == "" {
		return nil, fmt.Errorf("pod name is required")
	}
	if clientFactory == nil {
		clientFactory = DefaultOpenBaoClientFactory
	}

	apiClient, err := clientFactory(portopenbao.ClientConfig{
		ClusterKey:          fmt.Sprintf("%s/%s", cluster.Namespace, cluster.Name),
		BaseURL:             ClusterPodURL(cluster, podName),
		CACert:              caCert,
		TLSServerName:       portopenbao.ComputeTLSServerName(cluster),
		ConnectionTimeout:   opts.ConnectionTimeout,
		RequestTimeout:      opts.RequestTimeout,
		SmartClientDisabled: opts.SmartClientDisabled,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for pod %s: %w", podName, err)
	}
	return apiClient, nil
}

// IsClusterPodLeader checks whether a specific cluster pod currently serves as leader.
func IsClusterPodLeader(
	ctx context.Context,
	k8sClient client.Client,
	clientFactory OpenBaoClientFactory,
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	opts ClusterPodClientOptions,
) (bool, error) {
	caCert, err := LoadClusterCACert(ctx, k8sClient, cluster)
	if err != nil {
		return false, fmt.Errorf("failed to load cluster trust bundle: %w", err)
	}

	return checkPodLeadership(ctx, cluster, podName, caCert, clientFactory, opts)
}

func checkPodLeadership(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string,
	caCert []byte, clientFactory OpenBaoClientFactory, opts ClusterPodClientOptions,
) (bool, error) {
	apiClient, err := NewClusterPodClient(cluster, podName, caCert, clientFactory, opts)
	if err != nil {
		return false, err
	}

	isLeader, err := apiClient.IsLeader(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check leadership for pod %s: %w", podName, err)
	}

	return isLeader, nil
}

// FindClusterLeaderPod first trusts an unambiguous leader label and then falls
// back to direct API probing across eligible pods.
func FindClusterLeaderPod(
	ctx context.Context,
	logger logr.Logger,
	k8sClient client.Client,
	clientFactory OpenBaoClientFactory,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pods []corev1.Pod,
	opts ClusterPodClientOptions,
) (podName string, source string, ok bool) {
	leaderPod, found, err := FindLeaderPodByLabel(pods)
	if err != nil {
		logger.V(1).Info("Unable to determine leader from pod labels; falling back to API leader check", "error", err)
	} else if found {
		return leaderPod, "label", true
	}

	caCert, err := LoadClusterCACert(ctx, k8sClient, cluster)
	if err != nil {
		logger.V(1).Info("Failed to load cluster CA certificate; cannot use API leader fallback", "error", err)
		return "", "", false
	}

	for i := range pods {
		pod := &pods[i]
		if !eligibleLeaderProbePod(pod) {
			continue
		}
		leader, err := checkPodLeadership(ctx, cluster, pod.Name, caCert, clientFactory, opts)
		if err != nil {
			logger.V(1).Info("Leader check failed for pod", "pod", pod.Name, "error", err)
			continue
		}
		if leader {
			return pod.Name, "api", true
		}
	}

	return "", "", false
}
