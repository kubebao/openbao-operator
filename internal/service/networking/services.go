package networking

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func headlessService(cluster *openbaov1alpha1.OpenBaoCluster) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.HeadlessServiceName(cluster),
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Spec: corev1.ServiceSpec{
			// Publish both address families for peer discovery when available.
			IPFamilyPolicy:           ptr.To(corev1.IPFamilyPolicyPreferDualStack),
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector:                 resourceidentity.ServicePodSelector(cluster),
			Ports: []corev1.ServicePort{
				{
					Name:     "api",
					Port:     constants.PortAPI,
					Protocol: corev1.ProtocolTCP,
				},
			},
		},
	}
}

func (m *Manager) ensureHeadlessService(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	service := headlessService(cluster)
	if err := m.applyResource(ctx, service, cluster); err != nil {
		return fmt.Errorf("failed to ensure headless Service %s/%s: %w", cluster.Namespace, service.Name, err)
	}

	return nil
}

func (m *Manager) ensureExternalService(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	name := resourceidentity.PublicServiceName(cluster)
	if portworkload.PublicServiceRequired(cluster) {
		cfg := ptr.Deref(cluster.Spec.Service, openbaov1alpha1.ServiceConfig{})
		service := clientService(cluster, name, resourceidentity.ServicePodSelector(cluster), cfg)
		if err := m.applyResource(ctx, service, cluster); err != nil {
			return fmt.Errorf("failed to ensure external Service %s/%s: %w", cluster.Namespace, name, err)
		}
	} else if err := m.deleteServiceIfExists(ctx, cluster, name); err != nil {
		return fmt.Errorf("failed to delete external Service %s/%s: %w", cluster.Namespace, name, err)
	}

	// Remove revision-specific backends only after the stable Service is reconciled.
	for _, legacy := range []string{name + "-blue", name + "-green"} {
		if err := m.deleteServiceIfExists(ctx, cluster, legacy); err != nil {
			return fmt.Errorf("failed to delete legacy external Service %s/%s: %w", cluster.Namespace, legacy, err)
		}
	}
	return nil
}

func (m *Manager) ensureReadReplicaService(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	name := resourceidentity.ReadReplicaServiceName(cluster)
	enabled := cluster.Spec.ReadReplicas != nil &&
		portworkload.RollingInputsFor(cluster).ReadReplicas > 0 &&
		cluster.Spec.ReadReplicas.Service != nil &&
		cluster.Spec.ReadReplicas.Service.Enabled
	if !enabled {
		if err := m.deleteServiceIfExists(ctx, cluster, name); err != nil {
			return fmt.Errorf("failed to delete read-replica Service %s/%s: %w", cluster.Namespace, name, err)
		}
		return nil
	}

	cfg := cluster.Spec.ReadReplicas.Service
	selector := resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	selector[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
	service := clientService(cluster, name, selector, openbaov1alpha1.ServiceConfig{
		Type: cfg.Type, Annotations: cfg.Annotations,
		IPFamilyPolicy: cfg.IPFamilyPolicy, IPFamilies: cfg.IPFamilies,
	})
	if err := m.applyResource(ctx, service, cluster); err != nil {
		return fmt.Errorf("failed to ensure read-replica Service %s/%s: %w", cluster.Namespace, name, err)
	}
	return nil
}

func clientService(cluster *openbaov1alpha1.OpenBaoCluster, name string, selector map[string]string,
	cfg openbaov1alpha1.ServiceConfig,
) *corev1.Service {
	if cfg.Type == "" {
		cfg.Type = corev1.ServiceTypeClusterIP
	}
	annotations := make(map[string]string, len(cfg.Annotations))
	maps.Copy(annotations, cfg.Annotations)
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: cluster.Namespace,
			Labels: resourceidentity.Labels(cluster), Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			IPFamilyPolicy: cfg.IPFamilyPolicy,
			IPFamilies:     cfg.IPFamilies,
			Type:           cfg.Type,
			Selector:       selector,
			Ports:          []corev1.ServicePort{{Name: "api", Port: constants.PortAPI, Protocol: corev1.ProtocolTCP}},
		},
	}
}

func (m *Manager) ensureMetricsService(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	svcName := metricsServiceName(cluster)
	if !workloadServiceMonitorEnabled(cluster) {
		if err := m.deleteServiceIfExists(ctx, cluster, svcName); err != nil {
			return fmt.Errorf("failed to delete metrics Service %s/%s: %w", cluster.Namespace, svcName, err)
		}
		return nil
	}

	labels := metricsResourceLabels(cluster)
	selector := resourceidentity.ServicePodSelector(cluster)
	if !workloadMetricsAllNodes(cluster) {
		selector[portopenbao.LabelActive] = labelValueTrue
	}

	serviceType := corev1.ServiceTypeClusterIP
	publishNotReady := false
	servicePort := int32(constants.PortAPI)
	targetPort := intstr.FromString("api")
	if metricsOnlyListenerEnabled(cluster) {
		servicePort = metricsOnlyListenerPort(cluster)
		targetPort = intstr.FromString("metrics")
	}
	if workloadMetricsAllNodes(cluster) {
		serviceType = corev1.ServiceTypeClusterIP
		publishNotReady = true
	}

	service := &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			IPFamilyPolicy:           ptr.To(corev1.IPFamilyPolicyPreferDualStack),
			Type:                     serviceType,
			ClusterIP:                clusterIPForMetricsService(cluster),
			PublishNotReadyAddresses: publishNotReady,
			Selector:                 selector,
			Ports: []corev1.ServicePort{
				{
					Name:       metricsServicePortName,
					Port:       servicePort,
					TargetPort: targetPort,
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}

	if err := m.applyResource(ctx, service, cluster); err != nil {
		return fmt.Errorf("failed to ensure metrics Service %s/%s: %w", cluster.Namespace, svcName, err)
	}

	return nil
}

func clusterIPForMetricsService(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if workloadMetricsAllNodes(cluster) {
		return corev1.ClusterIPNone
	}
	return ""
}

// ensureACMEChallengeService manages a dedicated Service for ACME validation in ACME TLS mode.
//
// In ACME mode, OpenBao must complete ACME challenges before it can become Ready (it has no
// serving certificate yet). Most Kubernetes Services only publish ready pod endpoints, creating
// a circular dependency. This Service sets PublishNotReadyAddresses so ACME validators can reach
// pods while they are still initializing.
//
// The Service exposes standard ACME ports (80/443) and forwards to the OpenBao listener port
// (8200). This is particularly useful for private ACME CAs running inside the cluster.
func (m *Manager) ensureACMEChallengeService(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	enabled := portworkload.ACMEChallengeRequired(cluster)
	svcName := resourceidentity.ACMEServiceName(cluster)

	if !enabled {
		if err := m.deleteServiceIfExists(ctx, cluster, svcName); err != nil {
			return fmt.Errorf("failed to delete ACME challenge Service %s/%s: %w", cluster.Namespace, svcName, err)
		}
		return nil
	}

	selectorLabels := resourceidentity.ServicePodSelector(cluster)

	service := &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Spec: corev1.ServiceSpec{
			IPFamilyPolicy:           ptr.To(corev1.IPFamilyPolicyPreferDualStack),
			Type:                     corev1.ServiceTypeClusterIP,
			PublishNotReadyAddresses: true,
			Selector:                 selectorLabels,
			Ports: []corev1.ServicePort{
				{
					Name:       "http-80",
					Protocol:   corev1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(constants.PortAPI),
				},
				{
					Name:       "https-443",
					Protocol:   corev1.ProtocolTCP,
					Port:       443,
					TargetPort: intstr.FromInt(constants.PortAPI),
				},
			},
		},
	}

	if err := m.applyResource(ctx, service, cluster); err != nil {
		return fmt.Errorf("failed to ensure ACME challenge Service %s/%s: %w", cluster.Namespace, svcName, err)
	}

	return nil
}

// deleteServiceIfExists deletes an operator-owned Service with the given name if it exists.
func (m *Manager) deleteServiceIfExists(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}

	service := &corev1.Service{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	if err := m.reader.Get(ctx, key, service); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := resourceownership.RequireOwnerProof("delete Service", service, cluster); err != nil {
		return err
	}
	if service.UID == "" || service.ResourceVersion == "" {
		return fmt.Errorf("cannot delete Service %s without its UID and resourceVersion", key)
	}
	// The same Service can change owners between the live read and the delete.
	match := client.Preconditions{UID: &service.UID, ResourceVersion: &service.ResourceVersion}
	return client.IgnoreNotFound(m.client.Delete(ctx, service, match))
}

// ErrServiceIPFamilyChangeNotSupported identifies a request to change an existing
// Service's immutable primary IP family.
var ErrServiceIPFamilyChangeNotSupported = errors.New("primary IP family change is not supported")

func (m *Manager) validateServicePrimaryIPFamily(ctx context.Context, desired *corev1.Service) error {
	if len(desired.Spec.IPFamilies) == 0 {
		return nil
	}
	existing := &corev1.Service{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to read Service %s/%s IP families: %w", desired.Namespace, desired.Name, err)
	}
	if len(existing.Spec.IPFamilies) == 0 || existing.Spec.IPFamilies[0] == desired.Spec.IPFamilies[0] {
		return nil
	}
	return fmt.Errorf(
		"%w: Service %s/%s uses %s, but the configuration requests %s; keep %s first in ipFamilies or omit ipFamilies to retain the allocated family",
		ErrServiceIPFamilyChangeNotSupported, desired.Namespace, desired.Name,
		existing.Spec.IPFamilies[0], desired.Spec.IPFamilies[0], existing.Spec.IPFamilies[0],
	)
}
