package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubebao/openbao-operator/internal/adapter/auth"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const platformDiscoveryTimeout = 10 * time.Second

func detectPlatform(ctx context.Context, cfg *rest.Config) (string, error) {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return "", fmt.Errorf("create platform discovery client: %w", err)
	}

	discoveryCtx, cancel := context.WithTimeout(ctx, platformDiscoveryTimeout)
	defer cancel()
	// Request the named API groups in legacy JSON format so discovery remains
	// cancellable. ServerGroups does not accept the startup context.
	groups := &metav1.APIGroupList{}
	if err := discoveryClient.RESTClient().Get().AbsPath("/apis").
		SetHeader("Accept", "application/json").Do(discoveryCtx).Into(groups); err != nil {
		return "", fmt.Errorf("discover target platform: %w", err)
	}

	for _, group := range groups.Groups {
		if group.Name == "security.openshift.io" {
			return constants.PlatformOpenShift, nil
		}
	}
	return constants.PlatformKubernetes, nil
}

func configuredPlatform(configured, environment string) (string, error) {
	platform := configured
	if strings.TrimSpace(environment) != "" {
		platform = environment
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		platform = constants.PlatformAuto
	}
	switch platform {
	case constants.PlatformAuto, constants.PlatformKubernetes, constants.PlatformOpenShift:
		return platform, nil
	default:
		return "", fmt.Errorf("invalid target platform %q: expected auto, kubernetes, or openshift", platform)
	}
}

func resolvePlatform(ctx context.Context, config *rest.Config, configured string) (string, error) {
	if configured == constants.PlatformAuto {
		detected, err := detectPlatform(ctx, config)
		if err != nil {
			return "", err
		}
		setupLog.Info("Auto-detected target platform", "platform", detected)
		return detected, nil
	}
	return configured, nil
}

func newManagerOptions(
	scheme *runtime.Scheme,
	metricsServerOptions metricsserver.Options,
	probeAddr string,
	enableLeaderElection bool,
	watchNamespace string,
) ctrl.Options {
	singleTenantMode := watchNamespace != ""
	mgrOpts := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "openbao-controller-leader.openbao.org",
	}

	if singleTenantMode {
		mgrOpts.Cache = cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				watchNamespace: {},
			},
		}
		return mgrOpts
	}

	disableForCache := []client.Object{
		&corev1.Secret{},
		&batchv1.Job{},
		&appsv1.StatefulSet{},
		&corev1.Service{},
		&corev1.ConfigMap{},
		&corev1.Namespace{},
		&policyv1.PodDisruptionBudget{},
		&networkingv1.Ingress{},
		&networkingv1.NetworkPolicy{},
		&rbacv1.Role{},
		&rbacv1.RoleBinding{},
		&corev1.ServiceAccount{},
		&corev1.Pod{},
		&corev1.PersistentVolumeClaim{},
		&discoveryv1.EndpointSlice{},
		&gatewayv1.HTTPRoute{},
		&gatewayv1.TLSRoute{},
		&gatewayv1.BackendTLSPolicy{},
	}
	mgrOpts.Client = client.Options{
		Cache: &client.CacheOptions{
			DisableFor: disableForCache,
		},
	}
	return mgrOpts
}

func discoverStartupOIDC(ctx context.Context, config *rest.Config) appopenbaocluster.RuntimeOIDCConfig {
	oidcConfig, err := auth.DiscoverConfig(ctx, config, "")
	if err != nil {
		setupLog.Error(err, "Failed to discover Kubernetes OIDC configuration. Hardened profile requires OIDC.")
		if oidcConfig == nil {
			oidcConfig = &portauth.OIDCConfig{}
		}
	} else {
		setupLog.Info("Discovered Kubernetes OIDC configuration")
		if oidcConfig.JWKSURL != "" {
			setupLog.Info("Selected OIDC JWKS URL for operator bootstrap")
		}
		if len(oidcConfig.JWKSKeys) > 0 {
			setupLog.Info("Fetched OIDC JWKS public keys", "count", len(oidcConfig.JWKSKeys))
		}
	}
	if err != nil && oidcConfig.IssuerURL != "" {
		setupLog.Info("Continuing with partial OIDC discovery results")
	}
	return appopenbaocluster.RuntimeOIDCConfig{
		RestConfig: config, Startup: *oidcConfig, Discover: auth.DiscoverConfig,
		DiscoveryStatusCode: portauth.DiscoveryStatusCode,
	}
}

func operatorNamespaceFromEnv() string {
	operatorNamespace := os.Getenv("POD_NAMESPACE")
	if operatorNamespace == "" {
		operatorNamespace = "openbao-operator-system"
		setupLog.Info("POD_NAMESPACE not set, using default", "namespace", operatorNamespace)
		return operatorNamespace
	}

	setupLog.Info("Using operator namespace from POD_NAMESPACE", "namespace", operatorNamespace)
	return operatorNamespace
}

func watchNamespaceFromEnv() string {
	return os.Getenv("WATCH_NAMESPACE")
}

func logTenancyMode(watchNamespace string) {
	if watchNamespace != "" {
		setupLog.Info("Running in single-tenant mode",
			"watch_namespace", watchNamespace,
			"caching", "enabled",
			"reconciliation", "event-driven",
		)
		return
	}

	setupLog.Info("Running in multi-tenant mode",
		"caching", "disabled",
		"reconciliation", "polling-based",
	)
}

func unavailableHelperImageDefaultFields() []string {
	checks := []struct {
		field string
		fn    func() (string, error)
	}{
		{field: "spec.initContainer.image", fn: constants.DefaultInitImage},
		{field: "spec.backup.image", fn: constants.DefaultBackupImage},
		{field: "spec.upgrade.image", fn: constants.DefaultUpgradeImage},
	}

	missing := make([]string, 0, len(checks))
	for _, check := range checks {
		if _, err := check.fn(); err == nil {
			continue
		}
		missing = append(missing, check.field)
	}

	return missing
}
