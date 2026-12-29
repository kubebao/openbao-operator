package controller

import (
	"context"
	"fmt"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func buildOpenBaoClusterApplications(
	mgr ctrl.Manager,
	runtime controllerProcessRuntime,
) *appopenbaocluster.Applications {
	return appopenbaocluster.NewRuntimeApplications(appopenbaocluster.RuntimeApplicationsConfig{
		Kubernetes: appopenbaocluster.RuntimeKubernetesConfig{
			Client:            mgr.GetClient(),
			APIReader:         mgr.GetAPIReader(),
			Scheme:            mgr.GetScheme(),
			RestConfig:        mgr.GetConfig(),
			OperatorNamespace: runtime.operatorNamespace,
			Platform:          runtime.platform,
			Recorder:          mgr.GetEventRecorder(controllerNameOpenBaoCluster),
		},
		OIDC:              runtime.oidcRuntime,
		OpenBao:           runtime.openBaoRuntime,
		ImageVerification: runtime.imageVerificationRuntime,
	})
}

func openBaoClusterPodClientFactory(
	c client.Client,
	baseConfig portopenbao.ClientConfig,
	factory portopenbao.ClientFactory,
) func(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (portopenbao.ClusterActions, error) {
	return func(
		ctx context.Context,
		cluster *openbaov1alpha1.OpenBaoCluster,
		podName string,
	) (portopenbao.ClusterActions, error) {
		if factory == nil {
			return nil, fmt.Errorf("OpenBao client factory is not configured")
		}

		config := baseConfig
		config.BaseURL = "https://" + fmt.Sprintf("%s.%s.%s.svc:8200", podName, cluster.Name, cluster.Namespace)
		config.TLSServerName = portopenbao.ComputeTLSServerName(cluster)

		caCert, err := openbaotls.LoadClusterTrustBundle(ctx, c, cluster)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to load cluster trust bundle for %s/%s: %w",
				cluster.Namespace,
				cluster.Name,
				err,
			)
		}
		config.CACert = caCert

		return factory(config)
	}
}

func openBaoClusterOIDCDiscoverer(discover portauth.DiscoverConfigFunc) func(
	ctx context.Context,
	config *rest.Config,
) (*appopenbaocluster.OIDCConfig, error) {
	return func(ctx context.Context, config *rest.Config) (*appopenbaocluster.OIDCConfig, error) {
		if discover == nil {
			return nil, fmt.Errorf("OIDC discovery is not configured")
		}
		discovered, err := discover(ctx, config, "")
		if err != nil {
			return nil, err
		}
		if discovered == nil {
			return nil, nil
		}
		return &appopenbaocluster.OIDCConfig{
			IssuerURL:          discovered.IssuerURL,
			OIDCDiscoveryURL:   discovered.OIDCDiscoveryURL,
			OIDCDiscoveryCAPEM: discovered.OIDCDiscoveryCAPEM,
			JWKSURL:            discovered.JWKSURL,
			JWKSCAPEM:          discovered.JWKSCAPEM,
			JWKSKeys:           discovered.JWKSKeys,
		}, nil
	}
}
