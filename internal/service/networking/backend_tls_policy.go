package networking

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ensureBackendTLSPolicy manages the Gateway API BackendTLSPolicy for the OpenBaoCluster.
func (m *Manager) ensureBackendTLSPolicy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	gatewayCfg := cluster.Spec.Gateway
	opts := optionalResourceOptions{
		kind:              "BackendTLSPolicy",
		apiVersion:        "gateway.networking.k8s.io/v1",
		name:              client.ObjectKey{Namespace: cluster.Namespace, Name: backendTLSPolicyName(cluster)},
		logger:            logger,
		logKey:            "backendtlspolicy",
		deleteDisabledMsg: "BackendTLSPolicy no longer enabled; deleting",
		deleteInvalidMsg:  "BackendTLSPolicy configuration invalid; deleting existing BackendTLSPolicy",
		newEmpty:          func() client.Object { return &gatewayv1.BackendTLSPolicy{} },
		buildDesired: func() (client.Object, bool, error) {
			desired := buildBackendTLSPolicy(cluster)
			return desired, desired != nil, nil
		},
		degradeOnCRDMissing: true,
	}
	if gatewayCfg != nil && gatewayCfg.TLSPassthrough {
		opts.logger = logger.V(1)
		return m.deleteOptionalResource(ctx, cluster, opts,
			"BackendTLSPolicy not needed with TLS passthrough; deleting", allowMissingAPIOnRead)
	}

	opts.enabled = gatewayCfg != nil && gatewayCfg.Enabled
	if gatewayCfg != nil && gatewayCfg.BackendTLS != nil && gatewayCfg.BackendTLS.Enabled != nil {
		opts.enabled = *gatewayCfg.BackendTLS.Enabled
	}
	if opts.enabled && !cluster.Spec.TLS.Enabled {
		logger.V(1).Info("BackendTLSPolicy requires TLS to be enabled; skipping", "tls_enabled", cluster.Spec.TLS.Enabled)
		return nil
	}
	return m.reconcileOptionalResource(ctx, cluster, opts)
}

// buildBackendTLSPolicy constructs a BackendTLSPolicy for the given OpenBaoCluster.
func buildBackendTLSPolicy(cluster *openbaov1alpha1.OpenBaoCluster) *gatewayv1.BackendTLSPolicy {
	gatewayCfg := cluster.Spec.Gateway
	if gatewayCfg == nil || !gatewayCfg.Enabled || !cluster.Spec.TLS.Enabled {
		return nil
	}

	backendTLSEnabled := true
	if gatewayCfg.BackendTLS != nil && gatewayCfg.BackendTLS.Enabled != nil {
		backendTLSEnabled = *gatewayCfg.BackendTLS.Enabled
	}
	if !backendTLSEnabled {
		return nil
	}

	backendServiceName := resourceidentity.PublicServiceName(cluster)
	caConfigMapName := cluster.Name + constants.SuffixTLSCA

	hostname := ""
	if gatewayCfg.BackendTLS != nil {
		hostname = gatewayCfg.BackendTLS.Hostname
	}
	if strings.TrimSpace(hostname) == "" {
		hostname = portopenbao.ComputeTLSServerName(cluster)
	}

	targetRefs := []gatewayv1.LocalPolicyTargetReferenceWithSectionName{
		{
			LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
				Group: gatewayv1.Group(""),
				Kind:  gatewayv1.Kind("Service"),
				Name:  gatewayv1.ObjectName(backendServiceName),
			},
		},
	}

	return &gatewayv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backendTLSPolicyName(cluster),
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: targetRefs,
			Validation: gatewayv1.BackendTLSPolicyValidation{
				CACertificateRefs: []gatewayv1.LocalObjectReference{
					{
						Group: "",
						Kind:  "ConfigMap",
						Name:  gatewayv1.ObjectName(caConfigMapName),
					},
				},
				Hostname: gatewayv1.PreciseHostname(hostname),
			},
		},
	}
}

func backendTLSPolicyName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + backendTLSPolicySuffix
}

func (m *Manager) ensureGatewayCAConfigMap(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	gatewayCfg := cluster.Spec.Gateway
	enabled := gatewayCfg != nil && gatewayCfg.Enabled
	configMapName := cluster.Name + constants.SuffixTLSCA

	if !enabled {
		return m.deleteOptionalResource(ctx, cluster, optionalResourceOptions{
			kind:     "Gateway CA ConfigMap",
			name:     client.ObjectKey{Namespace: cluster.Namespace, Name: configMapName},
			logger:   logger,
			logKey:   "configmap",
			newEmpty: func() client.Object { return &corev1.ConfigMap{} },
		}, "Gateway disabled; deleting CA ConfigMap", requireAPI)
	}

	caSecretName := cluster.Name + constants.SuffixTLSCA
	caSecret := &corev1.Secret{}
	if err := m.client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName,
	}, caSecret); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("CA Secret not found; skipping Gateway CA ConfigMap creation", "secret", caSecretName)
			return nil
		}
		if apierrors.IsForbidden(err) {
			logger.V(1).Info("CA Secret access forbidden (likely waiting for RBAC); skipping Gateway CA ConfigMap creation", "secret", caSecretName)
			return nil
		}
		return fmt.Errorf("failed to get CA Secret %s/%s: %w", cluster.Namespace, caSecretName, err)
	}

	caCertPEM, ok := caSecret.Data["ca.crt"]
	if !ok || len(caCertPEM) == 0 {
		return fmt.Errorf("CA Secret %s/%s missing 'ca.crt' key", cluster.Namespace, caSecretName)
	}

	configMap := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Data: map[string]string{
			"ca.crt": string(caCertPEM),
		},
	}

	if err := m.applyResource(ctx, configMap, cluster); err != nil {
		return fmt.Errorf("failed to ensure Gateway CA ConfigMap %s/%s: %w", cluster.Namespace, configMapName, err)
	}

	return nil
}
