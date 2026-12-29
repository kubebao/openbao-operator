package workload

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"

	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// podInputs is a snapshot of one pool's requirements. The renderer needs no
// access to the cluster object, the operator environment or configuration data.
type podInputs struct {
	settings       podSettings
	runtime        podRuntime
	config         podConfig
	bootstrap      bootstrapInputs
	seal           sealWiring
	serviceAccount string
	projectAPI     bool
}

type podRuntime struct {
	image, initImage string
	pullSecrets      []corev1.LocalObjectReference
	metricsPort      int32
	startupFailures  int32
	probeServerName  string
	probeCAFile      string
	watchCertificate bool
}

type podConfig struct {
	configMap  string
	tlsSecret  string
	mountCache bool
	cacheClaim string
	auditClaim string
	auditPath  string
	pluginDir  bool
}

type bootstrapInputs struct {
	configMap string
	secrets   []initmanager.SecretInput
}

// Self-init configuration remains mounted after initialization. Only the
// bootstrap Pod needs the Secret projections. Joining Pods skip both.
func resolveBootstrap(
	cluster *openbaov1alpha1.OpenBaoCluster, initialized, disabled bool,
) (bootstrapInputs, error) {
	init := cluster.Spec.SelfInit
	if disabled || init == nil || !init.Enabled {
		return bootstrapInputs{}, nil
	}
	boot := bootstrapInputs{configMap: resourceidentity.ConfigInitMapName(cluster)}
	if initialized || cluster.Status.Initialized || cluster.Status.SelfInitialized {
		return boot, nil
	}
	secrets, err := initmanager.SecretInputs(init.Requests)
	if err != nil {
		return bootstrapInputs{}, err
	}
	boot.secrets = secrets
	return boot, nil
}

func resolvePodInputs(
	cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, platform, configContent string, boot bootstrapInputs,
) (podInputs, error) {
	// Validate the configured image even when verification supplied a digest.
	initImage, err := portworkload.ResolveInitContainerImage(cluster.Spec.InitContainer)
	if err != nil {
		return podInputs{}, fmt.Errorf("failed to get init container image: %w", err)
	}

	settings := resolvePodSettings(cluster, spec, platform)
	settings.annotations[configHashAnnotation] = computeConfigHash(configContent)
	runtime := podRuntime{
		image:           getContainerImage(cluster, spec.Image),
		initImage:       cmp.Or(spec.InitContainerImage, initImage),
		pullSecrets:     slices.Clone(cluster.Spec.ImagePullSecrets),
		startupFailures: portworkload.StartupProbeFailureThreshold(cluster.Spec.Probes),
		probeServerName: portopenbao.ComputeTLSServerName(cluster),
		probeCAFile:     constants.PathTLSCACert,
	}
	if metricsOnlyListenerEnabled(cluster) {
		runtime.metricsPort = metricsOnlyListenerPort(cluster)
	}
	config := podConfig{
		configMap:  configMapNameForSpec(cluster, spec),
		auditClaim: portopenbao.AuditFileStorageClaimName(cluster),
		auditPath:  portopenbao.AuditFileStorageMountPath(cluster),
		pluginDir:  usesDeclarativeOCIPluginDownload(cluster),
	}
	if !portopenbao.UsesACMEMode(cluster) {
		config.tlsSecret = resourceidentity.TLSServerSecretName(cluster)
		runtime.watchCertificate = !portopenbao.UsesNativeTLSAutoReload(cluster)
	} else if cluster.Spec.TLS.ACME != nil {
		config.mountCache = portopenbao.HasACMESharedCache(cluster)
		config.cacheClaim = portopenbao.ACMESharedCacheClaimName(cluster)
		// Probes verify the issued certificate against system roots or the PKI
		// CA next to the CA used to connect to the ACME directory.
		runtime.probeCAFile = ""
		if c := cluster.Spec.Configuration; c != nil && c.ACMECARoot != "" {
			runtime.probeCAFile = path.Join(path.Dir(c.ACMECARoot), "pki-ca.crt")
		}
	}
	return podInputs{
		settings:       settings,
		runtime:        runtime,
		config:         config,
		bootstrap:      boot,
		seal:           resolveSealWiring(cluster, spec.staticUnsealSecret),
		serviceAccount: resourceidentity.ServiceAccountName(cluster),
		projectAPI:     cluster.Annotations[constants.AnnotationRestoreOrigin] == "",
	}, nil
}

func getContainerImage(cluster *openbaov1alpha1.OpenBaoCluster, verifiedImageDigest string) string {
	if image := cmp.Or(verifiedImageDigest, cluster.Spec.Image); image != "" {
		return image
	}
	return constants.GetOpenBaoImage(cluster.Spec.Version)
}

func computeConfigHash(configContent string) string {
	sum := sha256.Sum256([]byte(configContent))
	return hex.EncodeToString(sum[:])
}
