//go:build integration
// +build integration

package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func TestUsesStaticSeal(t *testing.T) {
	tests := []struct {
		name    string
		cluster *openbaov1alpha1.OpenBaoCluster
		want    bool
	}{
		{
			name: "nil unseal config",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Unseal: nil,
				},
			},
			want: true,
		},
		{
			name: "empty unseal type",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Unseal: &openbaov1alpha1.UnsealConfig{
						Type: "",
					},
				},
			},
			want: true,
		},
		{
			name: "static unseal type",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Unseal: &openbaov1alpha1.UnsealConfig{
						Type: "static",
					},
				},
			},
			want: true,
		},
		{
			name: "non-static unseal type",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Unseal: &openbaov1alpha1.UnsealConfig{
						Type: "aws-kms",
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usesStaticSeal(tt.cluster)
			if got != tt.want {
				t.Errorf("usesStaticSeal() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateUnsealKey(t *testing.T) {
	key, err := generateUnsealKey()
	if err != nil {
		t.Fatalf("generateUnsealKey() error = %v", err)
	}

	if len(key) != 32 {
		t.Errorf("generateUnsealKey() key length = %v, want 32", len(key))
	}

	// Generate multiple keys and verify they're different
	key2, err := generateUnsealKey()
	if err != nil {
		t.Fatalf("generateUnsealKey() error = %v", err)
	}

	if len(key2) != 32 {
		t.Errorf("generateUnsealKey() key2 length = %v, want 32", len(key2))
	}

	// Keys should be different (very unlikely to be the same)
	if string(key) == string(key2) {
		t.Error("generateUnsealKey() should generate different keys")
	}
}

func TestEnsureUnsealSecret_CreatesSecret(t *testing.T) {
	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	cluster := newMinimalCluster("test-cluster", "default")

	err := manager.ensureUnsealSecret(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureUnsealSecret() error = %v", err)
	}

	// Verify Secret was created
	secretName := resourceidentity.UnsealSecretName(cluster)
	secret := &corev1.Secret{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      secretName,
	}, secret)

	if err != nil {
		t.Fatalf("expected Secret to exist: %v", err)
	}

	if secret.Type != corev1.SecretTypeOpaque {
		t.Errorf("ensureUnsealSecret() secret.Type = %v, want %v", secret.Type, corev1.SecretTypeOpaque)
	}

	if secret.Immutable == nil || !*secret.Immutable {
		t.Error("ensureUnsealSecret() secret should be immutable")
	}

	if len(secret.Data[unsealSecretKey]) != 32 {
		t.Errorf("ensureUnsealSecret() key length = %v, want 32", len(secret.Data[unsealSecretKey]))
	}
}

func TestEnsureUnsealSecret_RejectsUnownedAlreadyExists(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	secretName := resourceidentity.UnsealSecretName(cluster)

	existingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: cluster.Namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			unsealSecretKey: []byte("existing-key"),
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClientWithObjects(t, existingSecret)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	err := manager.ensureUnsealSecret(ctx, logger, cluster)
	if err == nil || !strings.Contains(err.Error(), "requires managed controller owner") {
		t.Fatalf("ensureUnsealSecret() error = %v, want owner proof error", err)
	}
}

func TestEnsureUnsealSecret_ChecksExistingOwnerProof(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	secretName := resourceidentity.UnsealSecretName(cluster)

	existingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            secretName,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{bootstrapOwnerRef(cluster)},
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			unsealSecretKey: []byte("existing-key"),
		},
	}

	for _, tt := range []struct {
		name   string
		change func(*corev1.Secret)
	}{
		{name: "managed"},
		{name: "controller reference only", change: func(secret *corev1.Secret) { secret.Annotations = nil }},
		{name: "annotation only", change: func(secret *corev1.Secret) { secret.OwnerReferences = nil }},
		{name: "different owner name", change: func(secret *corev1.Secret) { secret.OwnerReferences[0].Name = "other" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			secret := existingSecret.DeepCopy()
			if tt.change != nil {
				tt.change(secret)
			}
			manager := NewManager(newTestClientWithObjects(t, secret), testScheme, "openbao-operator-system")
			err := manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster)
			if tt.change == nil {
				if err != nil {
					t.Fatalf("ensureUnsealSecret() error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "requires managed controller owner") {
				t.Fatalf("ensureUnsealSecret() error = %v, want owner proof error", err)
			}
		})
	}
}

func TestEnsureConfigMap_CreatesConfigMap(t *testing.T) {
	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	cluster := newMinimalCluster("test-cluster", "default")
	configContent := "test config content"

	err := manager.ensureConfigMap(ctx, logger, cluster, configContent)
	if err != nil {
		t.Fatalf("ensureConfigMap() error = %v", err)
	}

	// Verify ConfigMap was created
	cmName := resourceidentity.ConfigMapName(cluster)
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)

	if err != nil {
		t.Fatalf("expected ConfigMap to exist: %v", err)
	}

	if configMap.Data[configFileName] != configContent {
		t.Errorf("ensureConfigMap() config content = %v, want %v", configMap.Data[configFileName], configContent)
	}
}

func TestEnsureConfigMap_UpdatesConfigMap(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	cmName := resourceidentity.ConfigMapName(cluster)

	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cmName,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{bootstrapOwnerRef(cluster)},
		},
		Data: map[string]string{
			configFileName: "old config content",
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClientWithObjects(t, existingConfigMap)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	newConfigContent := "new config content"
	err := manager.ensureConfigMap(ctx, logger, cluster, newConfigContent)
	if err != nil {
		t.Fatalf("ensureConfigMap() error = %v", err)
	}

	// Verify ConfigMap was updated
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)

	if err != nil {
		t.Fatalf("expected ConfigMap to exist: %v", err)
	}

	if configMap.Data[configFileName] != newConfigContent {
		t.Errorf("ensureConfigMap() config content = %v, want %v", configMap.Data[configFileName], newConfigContent)
	}
}

func TestEnsureConfigMap_IsIdempotent(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	cmName := resourceidentity.ConfigMapName(cluster)
	configContent := "test config content"

	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cmName,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{bootstrapOwnerRef(cluster)},
		},
		Data: map[string]string{
			configFileName: configContent,
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClientWithObjects(t, existingConfigMap)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	// With SSA, applying the same state multiple times is idempotent
	// First apply should succeed
	err := manager.ensureConfigMap(ctx, logger, cluster, configContent)
	if err != nil {
		t.Fatalf("ensureConfigMap() first apply error = %v", err)
	}

	// Second apply with same content should also succeed (idempotent)
	err = manager.ensureConfigMap(ctx, logger, cluster, configContent)
	if err != nil {
		t.Fatalf("ensureConfigMap() second apply error = %v", err)
	}

	// Verify ConfigMap still exists and has correct content
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil {
		t.Fatalf("expected ConfigMap to exist after idempotent applies: %v", err)
	}
	if configMap.Data[configFileName] != configContent {
		t.Errorf("expected ConfigMap content to remain %q, got %q", configContent, configMap.Data[configFileName])
	}
}

func TestEnsureSelfInitConfigMap_Disabled(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: false,
	}
	cmName := resourceidentity.ConfigInitMapName(cluster)

	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cmName,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{bootstrapOwnerRef(cluster)},
		},
		Data: map[string]string{
			configFileName: "old init config",
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClientWithObjects(t, existingConfigMap)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}

	// Verify ConfigMap was deleted
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)

	if !apierrors.IsNotFound(err) {
		t.Errorf("expected ConfigMap to be deleted, got error: %v", err)
	}
}

func TestEnsureSelfInitConfigMap_SelfInitializedDisabledKeepsInertConfig(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.UID = types.UID("test-cluster-uid")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: false,
	}
	cluster.Status.SelfInitialized = true
	cmName := resourceidentity.ConfigInitMapName(cluster)

	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cmName,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{bootstrapOwnerRef(cluster)},
		},
		Data: map[string]string{
			configFileName: `initialize "old-bootstrap" {}`,
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClientWithObjects(t, existingConfigMap)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}

	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil {
		t.Fatalf("expected ConfigMap to remain: %v", err)
	}
	content := configMap.Data[configFileName]
	if content != completedSelfInitConfig {
		t.Fatalf("ConfigMap content = %q, want inert completed config %q", content, completedSelfInitConfig)
	}
	if strings.Contains(content, "initialize") {
		t.Fatalf("completed self-init ConfigMap still contains initialize stanza:\n%s", content)
	}
}

func TestEnsureSelfInitConfigMap_NotConfigured(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.Spec.SelfInit = nil

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	// Should not error when self-init is not configured
	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}
}

func TestEnsureSelfInitConfigMap_HardenedProfileWithBootstrap(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
			Enabled: true,
		}, // Opt-in to JWT bootstrap
		Requests: []openbaov1alpha1.SelfInitRequest{
			{
				Name:      "enable-stdout-audit",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "sys/audit/stdout",
				AuditDevice: &openbaov1alpha1.SelfInitAuditDevice{
					Type: "file",
					FileOptions: &openbaov1alpha1.FileAuditOptions{
						FilePath: "stdout",
					},
				},
			},
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")
	manager.SetOIDCConfig(&portauth.OIDCConfig{
		IssuerURL: "https://issuer.example",
		JWKSURL:   "https://issuer.example/keys",
	})

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}

	// Verify ConfigMap was created
	cmName := resourceidentity.ConfigInitMapName(cluster)
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil {
		t.Fatalf("expected ConfigMap to exist: %v", err)
	}

	content := configMap.Data[configFileName]
	if content == "" {
		t.Fatal("expected ConfigMap to have config content")
	}

	// Verify bootstrap HCL is included
	expectedSnippets := []string{
		`initialize "operator-bootstrap"`,
		`request "enable-jwt-auth"`,
		`request "config-jwt-auth"`,
		`request "create-operator-policy"`,
		`request "create-operator-role"`,
		`jwks_url`,
		`bound_issuer`,
		`bound_audiences`,
		`openbao-internal`,
	}

	for _, snippet := range expectedSnippets {
		if !strings.Contains(content, snippet) {
			t.Errorf("expected ConfigMap content to contain %q, got:\n%s", snippet, content)
		}
	}

	// Verify user requests are also included
	if !strings.Contains(content, `initialize "enable-stdout-audit"`) {
		t.Errorf("expected ConfigMap content to contain user request, got:\n%s", content)
	}
}

func TestEnsureSelfInitConfigMap_DevelopmentProfileWithBackupJWTAuthBootstraps(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		Image:    "openbao-backup:0.1.0",
		Schedule: "0 3 * * *",
		Target: openbaov1alpha1.BackupTarget{
			Endpoint:     "https://s3.amazonaws.com",
			Bucket:       "test-bucket",
			PathPrefix:   "backups",
			UsePathStyle: false,
		},
	}
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
			Enabled: true,
		}, // Opt-in to JWT bootstrap (required for backup JWT role creation)
		Requests: []openbaov1alpha1.SelfInitRequest{
			{
				Name:      "create-admin-policy",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "sys/policies/acl/admin",
				Policy: &openbaov1alpha1.SelfInitPolicy{
					Policy: `path "*" { capabilities = ["create"] }`,
				},
			},
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")
	manager.SetOIDCConfig(&portauth.OIDCConfig{
		IssuerURL: "https://issuer.example",
		JWKSURL:   "https://issuer.example/keys",
	})

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}

	cmName := resourceidentity.ConfigInitMapName(cluster)
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil {
		t.Fatalf("expected ConfigMap to exist: %v", err)
	}

	content := configMap.Data[configFileName]
	if content == "" {
		t.Fatal("expected ConfigMap to have config content")
	}

	expectedSnippets := []string{
		`initialize "operator-bootstrap"`,
		`request "enable-jwt-auth"`,
		`request "config-jwt-auth"`,
		`auth/jwt-operator/role/openbao-operator-backup`,
		`sys/policies/acl/openbao-operator-backup`,
	}

	for _, snippet := range expectedSnippets {
		if !strings.Contains(content, snippet) {
			t.Errorf("expected ConfigMap content to contain %q, got:\n%s", snippet, content)
		}
	}
}

func TestEnsureSelfInitConfigMap_SelfInitializedRendersInertConfig(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
			Enabled: true,
		},
		Requests: []openbaov1alpha1.SelfInitRequest{
			{
				Name:      "create-admin-policy",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "sys/policies/acl/admin",
				Policy: &openbaov1alpha1.SelfInitPolicy{
					Policy: `path "*" { capabilities = ["create"] }`,
				},
			},
		},
	}
	cluster.Status.SelfInitialized = true

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err != nil {
		t.Fatalf("ensureSelfInitConfigMap() error = %v", err)
	}

	cmName := resourceidentity.ConfigInitMapName(cluster)
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)
	if err != nil {
		t.Fatalf("expected ConfigMap to exist: %v", err)
	}

	content := configMap.Data[configFileName]
	if content != completedSelfInitConfig {
		t.Fatalf("ConfigMap content = %q, want inert completed config %q", content, completedSelfInitConfig)
	}
	for _, forbidden := range []string{
		`initialize "operator-bootstrap"`,
		`initialize "create-admin-policy"`,
		`request "create-operator-role"`,
		`sys/policies/acl/admin`,
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("completed self-init ConfigMap still contains executable bootstrap snippet %q:\n%s", forbidden, content)
		}
	}
}

func TestEnsureSelfInitConfigMap_RejectsBootstrapAudienceMismatch(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
			Enabled:  true,
			Audience: "custom-audience",
		},
	}

	ctx := context.Background()
	logger := logr.Discard()
	k8sClient := newTestClient(t)
	manager := NewManager(k8sClient, testScheme, "openbao-operator-system")
	manager.SetOIDCConfig(&portauth.OIDCConfig{
		IssuerURL: "https://kubernetes.default.svc",
		JWKSKeys: []string{
			"-----BEGIN PUBLIC KEY-----\ntest-public-key\n-----END PUBLIC KEY-----\n",
		},
	})

	err := manager.ensureSelfInitConfigMap(ctx, logger, cluster)
	if err == nil {
		t.Fatal("ensureSelfInitConfigMap() error = nil, want mismatch error")
	}
	if !errors.Is(err, ErrOIDCBootstrapAudienceMismatch) {
		t.Fatalf("ensureSelfInitConfigMap() error = %v, want ErrOIDCBootstrapAudienceMismatch", err)
	}
}

func TestDeleteConfigMap(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")
	cmName := resourceidentity.ConfigMapName(cluster)

	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: cluster.Namespace,
		},
		Data: map[string]string{
			configFileName: "test config",
		},
	}

	ctx := context.Background()
	k8sClient := newTestClientWithObjects(t, existingConfigMap)

	// Verify deleteConfigMap
	err := deleteConfigMap(ctx, k8sClient, cluster)
	if err != nil {
		t.Fatalf("deleteConfigMap() error = %v", err)
	}

	// Verify ConfigMap was deleted
	configMap := &corev1.ConfigMap{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cmName,
	}, configMap)

	if !apierrors.IsNotFound(err) {
		t.Errorf("expected ConfigMap to be deleted, got error: %v", err)
	}
}

func TestDeleteConfigMap_NotFound(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")

	ctx := context.Background()
	k8sClient := newTestClient(t)
	// Should not	// Verify deleteConfigMap is idempotent
	err := deleteConfigMap(ctx, k8sClient, cluster)
	if err != nil {
		t.Fatalf("deleteConfigMap() with missing ConfigMap should not error, got: %v", err)
	}
}

func TestDeleteSecrets(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")

	unsealSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.UnsealSecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}

	tlsCASecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tlsCASecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}

	tlsServerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.TLSServerSecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}

	ctx := context.Background()
	k8sClient := newTestClientWithObjects(t, unsealSecret, tlsCASecret, tlsServerSecret)
	// Verify deleteSecrets
	err := deleteSecrets(ctx, k8sClient, cluster)
	if err != nil {
		t.Fatalf("deleteSecrets() error = %v", err)
	}

	// Verify all secrets were deleted
	secrets := []string{
		resourceidentity.UnsealSecretName(cluster),
		tlsCASecretName(cluster),
		resourceidentity.TLSServerSecretName(cluster),
	}

	for _, secretName := range secrets {
		secret := &corev1.Secret{}
		err = k8sClient.Get(ctx, types.NamespacedName{
			Namespace: cluster.Namespace,
			Name:      secretName,
		}, secret)

		if !apierrors.IsNotFound(err) {
			t.Errorf("expected Secret %s to be deleted, got error: %v", secretName, err)
		}
	}
}

func TestDeleteSecrets_PartialMissing(t *testing.T) {
	cluster := newMinimalCluster("test-cluster", "default")

	// Only create one secret
	unsealSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.UnsealSecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}

	ctx := context.Background()
	k8sClient := newTestClientWithObjects(t, unsealSecret)
	// Should not error	// Verify deleteSecrets is idempotent
	err := deleteSecrets(ctx, k8sClient, cluster)
	if err != nil {
		t.Fatalf("deleteSecrets() with missing secrets should not error, got: %v", err)
	}
}

func bootstrapOwnerRef(cluster *openbaov1alpha1.OpenBaoCluster) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: openbaov1alpha1.GroupVersion.String(),
		Kind:       "OpenBaoCluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
		Controller: &controller,
	}
}

func TestEnsureUnsealSecret_ReferencedKeyRemainsAdministratorManaged(t *testing.T) {
	cluster := newMinimalCluster("static-recovery", "default")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type:                 "static",
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "snapshot-seal"},
	}
	c := newTestClient(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot-seal", Namespace: cluster.Namespace},
		Data:       map[string][]byte{"key": []byte("administrator-provided-key")},
	}
	if err := c.Create(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	version := secret.ResourceVersion
	manager := NewManager(c, testScheme, "openbao-operator-system")
	if err := manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: cluster.Namespace, Name: secret.Name}, secret); err != nil {
		t.Fatal(err)
	}
	if secret.ResourceVersion != version || len(secret.OwnerReferences) != 0 {
		t.Fatal("bootstrap modified or adopted the administrator's Secret")
	}
	generated := &corev1.Secret{}
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: cluster.Namespace, Name: resourceidentity.UnsealSecretName(cluster)}, generated); !apierrors.IsNotFound(err) {
		t.Fatalf("bootstrap must not generate a replacement key: %v", err)
	}
}
