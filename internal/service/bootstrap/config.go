package bootstrap

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"

	"github.com/go-logr/logr"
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
// Bootstrap uses create-only writes and checks existing Secrets through metadata.
// After initialization, a new key cannot unseal the existing data.
func (m *Manager) ensureUnsealSecret(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	// Referenced keys are administrator-managed. Kubernetes mounts the Secret;
	// the operator neither reads its key bytes nor adopts it.
	if cluster.Spec.Unseal != nil && cluster.Spec.Unseal.CredentialsSecretRef != nil {
		return nil
	}

	secretName := resourceidentity.UnsealSecretName(cluster)
	if cluster.Status.Initialized || cluster.Status.SelfInitialized {
		return m.requireExistingSecretOwnerProof(ctx, cluster, secretName, "use existing unseal Secret")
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

	// Attempt CREATE first. Existing Secrets are accepted only when metadata
	// proves they already belong to this OpenBaoCluster.
	if err := m.client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if proofErr := m.requireExistingSecretOwnerProof(ctx, cluster, secretName, "use existing unseal Secret"); proofErr != nil {
				return proofErr
			}
			logger.V(1).Info("Unseal Secret already exists; skipping creation", "secret", secretName)
			return nil
		}
		return fmt.Errorf("failed to create unseal Secret %s/%s: %w", cluster.Namespace, secretName, err)
	}

	logger.Info("Created unseal Secret", "secret", secretName)
	return nil
}

func (m *Manager) requireExistingSecretOwnerProof(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, secretName, action string) error {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := m.reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: secretName}, metadata); err != nil {
		return fmt.Errorf("failed to verify existing Secret %s/%s owner proof: %w", cluster.Namespace, secretName, err)
	}
	return resourceownership.RequireManagedControllerOwnerProof(action, metadata, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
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

// ensureConfigMap manages the config.hcl ConfigMap for the OpenBaoCluster using Server-Side Apply.
func (m *Manager) ensureConfigMap(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, configContent string) error {
	return m.ensureConfigMapWithName(ctx, cluster, resourceidentity.ConfigMapName(cluster), configContent)
}

func (m *Manager) ensureConfigMapWithName(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, cmName string, configContent string) error {
	if strings.TrimSpace(cmName) == "" {
		return fmt.Errorf("config ConfigMap name is required")
	}

	configMap := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Data: map[string]string{
			configFileName: configContent,
		},
	}

	if err := m.applyResource(ctx, configMap, cluster); err != nil {
		return fmt.Errorf("failed to ensure config ConfigMap %s/%s: %w", cluster.Namespace, cmName, err)
	}

	return nil
}

// Check the completion marker before rendering or deleting requests. Init can
// retire them before Workload publishes status, even if self-init is now disabled.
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

// UsesDynamicJWTKeys reports whether bootstrap can obtain keys without a fresh controller lookup.
func (m *Manager) UsesDynamicJWTKeys(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Annotations[constants.AnnotationRestoreOrigin] == "" && m.jwtBootstrapConfig(cluster).UsesDynamicKeys()
}

func (m *Manager) jwtBootstrapConfig(cluster *openbaov1alpha1.OpenBaoCluster) *configbuilder.OperatorBootstrapConfig {
	issuer := m.oidcIssuer
	if init := cluster.Spec.SelfInit; init != nil && init.OIDC != nil && init.OIDC.Issuer != "" {
		issuer = init.OIDC.Issuer
	}
	return &configbuilder.OperatorBootstrapConfig{
		OIDCIssuerURL:      issuer,
		OIDCDiscoveryURL:   m.oidcDiscoveryURL,
		OIDCDiscoveryCAPEM: m.oidcDiscoveryCAPEM,
		OIDCJWKSURL:        m.oidcJWKSURL,
		OIDCJWKSCAPEM:      m.oidcJWKSCAPEM,
		UsePublicJWKS:      m.oidcUsePublicJWKS,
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

		bootstrapConfig = m.jwtBootstrapConfig(cluster)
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

// SelfInitCompleted reports whether bootstrap inputs are no longer needed.
// The owned ConfigMap records completion before the cluster status update.
func (m *Manager) SelfInitCompleted(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if selfInitCompletedInStatus(cluster) {
		return true, nil
	}
	_, completed, err := m.observeSelfInitConfig(ctx, cluster)
	return completed, err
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
