package bootstrap

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/auth"
	configbuilder "github.com/kubebao/openbao-operator/internal/adapter/config"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const completedSelfInitConfig = constants.CompletedSelfInitConfig

// usesStaticSeal returns true if the cluster is configured to use the static seal
// (either by default when unseal config is nil, or explicitly when type is "static").
func usesStaticSeal(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if cluster.Spec.Unseal == nil {
		return true
	}
	if cluster.Spec.Unseal.Type == "" {
		return true
	}
	return cluster.Spec.Unseal.Type == "static"
}

// ensureUnsealSecret manages the static auto-unseal Secret for the OpenBaoCluster.
// Existing Secrets are checked through metadata only. A new key is created
// only while nothing shows that a voter could have used an earlier one.
func (m *Manager) ensureUnsealSecret(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	// Referenced keys are administrator-managed. Kubernetes mounts the Secret;
	// the operator neither reads its key bytes nor adopts it.
	if cluster.Spec.Unseal != nil && cluster.Spec.Unseal.CredentialsSecretRef != nil {
		return nil
	}

	secretName := resourceidentity.UnsealSecretName(cluster)
	missing := m.requireGeneratedUnsealSecret(ctx, cluster, secretName)
	if !apierrors.IsNotFound(missing) {
		return missing
	}
	used, err := m.unsealKeyMayBeInUse(ctx, cluster)
	if err != nil {
		return err
	}
	if used {
		return missing
	}

	// Generate key in memory
	key, genErr := generateUnsealKey()
	if genErr != nil {
		return fmt.Errorf("failed to generate unseal key for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, genErr)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: ptr.To(true), // Secure by default: prevent accidental overwrites
		Data: map[string][]byte{
			unsealSecretKey: key,
		},
	}

	// Set OwnerReference for garbage collection when the OpenBaoCluster is deleted.
	if err := controllerutil.SetControllerReference(cluster, secret, m.scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on unseal Secret %s/%s: %w", cluster.Namespace, secretName, err)
	}
	if err := resourceownership.SetOwnerUIDAnnotation(secret, cluster); err != nil {
		return err
	}

	if err := m.client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return m.requireGeneratedUnsealSecret(ctx, cluster, secretName)
		}
		return fmt.Errorf("failed to create unseal Secret %s/%s: %w", cluster.Namespace, secretName, err)
	}

	logger.Info("Created unseal Secret", "secret", secretName)
	return nil
}

// unsealKeyMayBeInUse reports whether a voter could have sealed data with an
// earlier key. Self-init completion and the first voter are both visible before
// status records initialization. If those records are lost, another pool of this
// cluster still shows earlier use, whichever Secret it mounts.
func (m *Manager) unsealKeyMayBeInUse(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if portworkload.InstallationStarted(&cluster.Status) {
		return true, nil
	}
	if _, completed, err := m.SelfInitState(ctx, cluster); err != nil || completed {
		return completed, err
	}
	voter := resourceidentity.VoterStatefulSetName(cluster, portworkload.ResolveVoterTopology(cluster).ActiveRevision)
	if voters, err := m.statefulSetMetadata(ctx, cluster.Namespace, voter); err != nil || voters != nil {
		return voters != nil, err
	}
	for _, name := range portworkload.SurvivingPoolNames(cluster) {
		pool, err := m.statefulSetMetadata(ctx, cluster.Namespace, name)
		if err != nil {
			return false, err
		}
		if pool == nil {
			continue
		}
		recorded, err := resourceownership.RecordsClusterHistory(pool, cluster)
		if err != nil {
			return false, fmt.Errorf("%w: %w", portopenbao.ErrStaticUnsealSourceUnverified, err)
		}
		if recorded {
			return true, nil
		}
	}
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, voter)
	return len(claims) > 0, err
}

// statefulSetMetadata returns nil if the StatefulSet does not exist.
func (m *Manager) statefulSetMetadata(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	set := &metav1.PartialObjectMetadata{}
	set.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, set); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("check StatefulSet %s/%s before creating an unseal key: %w", namespace, name, err)
	}
	return set, nil
}

func (m *Manager) requireGeneratedUnsealSecret(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) error {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := m.reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, metadata); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: restore the original unseal Secret %s/%s: %w",
				portopenbao.ErrStaticUnsealSourceUnverified, cluster.Namespace, name, err)
		}
		return fmt.Errorf("failed to verify existing Secret %s/%s owner proof: %w", cluster.Namespace, name, err)
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("use existing unseal", metadata, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return fmt.Errorf("%w: %w", portopenbao.ErrStaticUnsealSourceUnverified, err)
	}
	return nil
}

// generateUnsealKey generates a 32-byte random key for the static unseal Secret.
func generateUnsealKey() ([]byte, error) {
	// Generate 32 random bytes for the static unseal key.
	// The raw bytes are written directly to the Secret so that the mounted
	// file contains a 32-byte key compatible with OpenBao's static seal.
	raw := make([]byte, unsealKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("failed to read random bytes: %w", err)
	}

	return raw, nil
}

// Init can retire the requests before Workload persists status. Check the
// marker before rendering or deleting, even if self-init was just disabled.
func (m *Manager) ensureSelfInitConfigMap(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	observed, completed, err := m.observeSelfInitConfig(ctx, cluster)
	if err != nil || completed {
		return err
	}
	if observed != nil {
		if err := resourceownership.RequireOwnerProof("manage self-init ConfigMap", observed, cluster); err != nil {
			return err
		}
		if observed.ResourceVersion == "" {
			return fmt.Errorf("self-init ConfigMap %s/%s has no resource version", observed.Namespace, observed.Name)
		}
	}

	content, err := m.selfInitContent(cluster)
	if err != nil {
		return err
	}
	if content != "" {
		return m.applySelfInitConfigMap(ctx, cluster, observed, content)
	}
	if observed == nil {
		return nil
	}

	logger.Info("Deleting unused self-init configuration", "configmap", observed.Name)
	preconditions := client.Preconditions{UID: &observed.UID, ResourceVersion: &observed.ResourceVersion}
	if err := m.client.Delete(ctx, observed, preconditions); client.IgnoreNotFound(err) != nil {
		wrapped := fmt.Errorf("delete self-init ConfigMap %s/%s: %w", observed.Namespace, observed.Name, err)
		if apierrors.IsConflict(err) {
			return operatorerrors.WrapTransientClusterState(wrapped)
		}
		return wrapped
	}
	return nil
}

// UsesStaticJWTKeys reports whether the pending requests will pin the observed keys.
func (m *Manager) UsesStaticJWTKeys(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return m.jwtValidationConfig(cluster).UsesStaticJWTKeys(cluster)
}

func (m *Manager) jwtValidationConfig(cluster *openbaov1alpha1.OpenBaoCluster) *configbuilder.OperatorBootstrapConfig {
	issuer := m.oidcIssuer
	if shouldBootstrapJWTAuth(cluster) && cluster.Spec.SelfInit.OIDC.Issuer != "" {
		issuer = cluster.Spec.SelfInit.OIDC.Issuer
	}
	return &configbuilder.OperatorBootstrapConfig{
		OIDCIssuerURL:      issuer,
		OIDCDiscoveryURL:   m.oidcDiscoveryURL,
		OIDCDiscoveryCAPEM: m.oidcDiscoveryCAPEM,
		OIDCJWKSURL:        m.oidcJWKSURL,
		OIDCJWKSCAPEM:      m.oidcJWKSCAPEM,
		JWTKeysPEM:         m.oidcJWTKeys,
	}
}

func (m *Manager) selfInitContent(cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	if selfInitCompletedInStatus(cluster) {
		return completedSelfInitConfig, nil
	}
	if cluster.Spec.SelfInit == nil || !cluster.Spec.SelfInit.Enabled {
		return "", nil
	}

	var bootstrapConfig *configbuilder.OperatorBootstrapConfig
	if shouldBootstrapJWTAuth(cluster) {
		operatorAudience := auth.OpenBaoJWTAudience()
		if err := validateBootstrapAudience(cluster, operatorAudience); err != nil {
			return "", err
		}
		if m.oidcIssuer == "" {
			return "", fmt.Errorf("cannot configure OpenBao JWT auth: OIDC issuer could not be determined. Ensure the operator ServiceAccount can GET %q and %q on the Kubernetes API server (nonResourceURLs RBAC); optionally set spec.selfInit.oidc.issuer to override the issuer string", "/.well-known/openid-configuration", "/openid/v1/jwks")
		}
		if strings.TrimSpace(m.oidcDiscoveryURL) == "" && strings.TrimSpace(m.oidcJWKSURL) == "" && len(m.oidcJWTKeys) == 0 {
			return "", fmt.Errorf("cannot configure OpenBao JWT auth: OIDC validation material could not be determined. Ensure the operator ServiceAccount can GET %q and %q on the Kubernetes API server (nonResourceURLs RBAC)", "/.well-known/openid-configuration", "/openid/v1/jwks")
		}

		operatorNS := m.operatorNamespace
		if operatorNS == "" {
			operatorNS = "openbao-operator-system"
		}
		operatorSA := os.Getenv("OPERATOR_SERVICE_ACCOUNT_NAME")
		if operatorSA == "" {
			operatorSA = "openbao-operator-controller"
		}

		bootstrapConfig = m.jwtValidationConfig(cluster)
		bootstrapConfig.OperatorNS = operatorNS
		bootstrapConfig.OperatorSA = operatorSA
		bootstrapConfig.JWTAuthAudience = portauth.OperatorJWTAudience(operatorAudience)
	}

	// Render self-init stanzas
	initConfig, err := configbuilder.RenderSelfInitHCL(cluster, bootstrapConfig)
	if err != nil {
		return "", fmt.Errorf("failed to render self-init config.hcl for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	return string(initConfig), nil
}

func (m *Manager) applySelfInitConfigMap(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *corev1.ConfigMap, content string,
) error {
	desired := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.ConfigInitMapName(cluster),
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Data: map[string]string{configFileName: content},
	}
	// A second ownership read could accept a newer version containing the
	// completion marker. Keep absence create-only and bind updates to this read.
	if observed != nil {
		desired.UID, desired.ResourceVersion, desired.ManagedFields = observed.UID, observed.ResourceVersion, observed.ManagedFields
	}
	if err := resourceapply.PrepareOwned(desired, cluster, m.scheme); err != nil {
		return err
	}
	written, err := resourceapply.ApplyObserved(ctx, m.client, desired, "")
	if err != nil {
		return fmt.Errorf("publish self-init ConfigMap %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	if written.GetUID() == "" || written.GetResourceVersion() == "" || !resourceownership.HasOwnerProof(written, cluster) {
		return resourceapply.EnsureOwnedResourceProofStamped(ctx, m.client, m.scheme, cluster, written)
	}
	return nil
}

// SelfInitState returns the input observed before issuer discovery. An owned
// completion marker can precede status. Once status is set no read is needed.
func (m *Manager) SelfInitState(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*corev1.ConfigMap, bool, error) {
	if selfInitCompletedInStatus(cluster) {
		return nil, true, nil
	}
	return m.observeSelfInitConfig(ctx, cluster)
}

func selfInitCompletedInStatus(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Status.SelfInitialized || (cluster.Status.Initialized && cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled)
}

func (m *Manager) observeSelfInitConfig(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*corev1.ConfigMap, bool, error) {
	reader := m.reader
	if reader == nil {
		reader = m.client
	}
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}
	if err := reader.Get(ctx, key, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read self-init ConfigMap %s: %w", key, err)
	}
	completed, err := resourceownership.CheckSelfInitCompletionMarker("preserve completed self-init configuration", &cm, cluster)
	return &cm, completed, err
}

func shouldBootstrapJWTAuth(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return portauth.OperatorJWTBootstrapEnabled(cluster)
}
