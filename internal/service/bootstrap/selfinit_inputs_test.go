package bootstrap

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestSelfInitCompletionSurvivesStatusInterruption(t *testing.T) {
	for _, owned := range []bool{true, false} {
		t.Run(map[bool]string{true: "owned completion witness", false: "foreign completion witness"}[owned], func(t *testing.T) {
			cluster := newMinimalCluster("bao", "default")
			cluster.Spec.Version = "2.6.0"
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{Enabled: true, Requests: []openbaov1alpha1.SelfInitRequest{{
				Name: "login", Path: "auth/userpass/users/admin",
				DataFrom: map[string]openbaov1alpha1.SelfInitDataSource{
					"password": {SecretKeyRef: openbaov1alpha1.SelfInitSecretKeyReference{Name: "deleted-bootstrap", Key: "password"}},
				},
			}}}
			cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
				Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC, Size: "5Gi",
			}
			cluster.Spec.SelfInit.Requests = append(cluster.Spec.SelfInit.Requests, openbaov1alpha1.SelfInitRequest{
				Name:      "optional-audit",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "/sys/audit/optional",
				When:      &apiextensionsv1.JSON{Raw: []byte("false")},
				AuditDevice: &openbaov1alpha1.SelfInitAuditDevice{
					Type:        "file",
					FileOptions: &openbaov1alpha1.FileAuditOptions{FilePath: "/tmp/optional-audit.log"},
				},
			})

			// The completion ConfigMap was committed, but the controller stopped
			// before its Initialized/SelfInitialized status patch reached the API.
			completed := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: resourceidentity.ConfigInitMapName(cluster), Namespace: cluster.Namespace},
				Data:       map[string]string{configFileName: completedSelfInitConfig},
			}
			if owned {
				require.NoError(t, controllerutil.SetControllerReference(cluster, completed, testScheme))
				require.NoError(t, resourceownership.SetOwnerUIDAnnotation(completed, cluster))
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster, completed, ownedUnsealSecret(cluster)).Build()
			manager := NewManager(c, testScheme, "operator")
			config, err := manager.PrepareWorkload(context.Background(), logr.Discard(), cluster)
			if !owned {
				require.ErrorContains(t, err, "requires managed controller owner")
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, config)
			got := &corev1.ConfigMap{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(completed), got))
			require.Equal(t, completedSelfInitConfig, got.Data[configFileName])
			require.False(t, cluster.Status.Initialized, "preservation must not invent initialized status")
		})
	}
}

func TestSelfInitConfigWhenRequestsAreWithdrawn(t *testing.T) {
	for _, tt := range []struct {
		name                                                      string
		pending, legacy, recorded, previousOwner, explicitDisable bool
	}{
		{name: "retire pending requests", pending: true},
		{name: "explicit disable", explicitDisable: true},
		{name: "missing spec"},
		{name: "legacy marker before status", legacy: true},
		{name: "legacy marker after status", legacy: true, recorded: true},
		{name: "previous cluster marker", previousOwner: true},
		{name: "previous cluster input", previousOwner: true, pending: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "default")
			if tt.explicitDisable {
				cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{Enabled: false}
			}
			cluster.Status.Initialized, cluster.Status.SelfInitialized = tt.recorded, tt.recorded
			owner := cluster.DeepCopy()
			if tt.previousOwner {
				owner.UID = "previous"
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name: resourceidentity.ConfigInitMapName(cluster), Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster),
				},
				Data: map[string]string{configFileName: completedSelfInitConfig},
			}
			require.NoError(t, controllerutil.SetControllerReference(owner, cm, testScheme))
			if !tt.legacy {
				require.NoError(t, resourceownership.SetOwnerUIDAnnotation(cm, owner))
			}
			if tt.pending {
				cm.Data[configFileName] = "pending"
			}
			c := newTestClient(t)
			require.NoError(t, c.Create(t.Context(), cm))
			err := NewManager(c, testScheme, "operator").ensureSelfInitConfigMap(t.Context(), logr.Discard(), cluster)
			if tt.previousOwner {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.recorded, cluster.Status.SelfInitialized)
			require.Equal(t, tt.recorded, cluster.Status.Initialized)
			var got corev1.ConfigMap
			err = c.Get(t.Context(), client.ObjectKeyFromObject(cm), &got)
			if tt.pending && !tt.previousOwner {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, cm.ResourceVersion, got.ResourceVersion)
			require.Equal(t, cm.Data, got.Data)
			require.Equal(t, cm.Annotations, got.Annotations)
		})
	}
}

func TestSelfInitJWTVerificationMatchesRenderedKeys(t *testing.T) {
	const issuer = "https://issuer.example"
	const publisher = "https://publisher.example"
	for _, tt := range []struct {
		name, override, jwksCA string
		restore, static        bool
	}{
		{name: "JWKS has its own CA", jwksCA: "publisher-ca"},
		{name: "issuer override matches JWKS", override: publisher},
		{name: "issuer differs from JWKS", static: true},
		{name: "fresh restore pins observed keys", jwksCA: "publisher-ca", restore: true, static: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "default")
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: true, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true, Issuer: tt.override},
			}
			if tt.restore {
				cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "source"}
			}
			manager := NewManagerWithReaderAndOIDCConfig(nil, nil, nil, "operator", &portauth.OIDCConfig{
				IssuerURL: issuer, OIDCDiscoveryURL: "https://kubernetes.default.svc", OIDCDiscoveryCAPEM: "discovery-ca",
				JWKSURL: publisher + "/keys", JWKSCAPEM: tt.jwksCA, JWKSKeys: []string{"current-key"},
			})
			require.Equal(t, tt.static, manager.UsesStaticJWTKeys(cluster))
			content, err := manager.selfInitContent(cluster)
			require.NoError(t, err)
			require.NotContains(t, content, "oidc_discovery_url")
			if tt.static {
				require.Contains(t, content, "jwt_validation_pubkeys")
				require.Contains(t, content, "current-key")
				require.NotContains(t, content, "jwks_url")
			} else {
				require.Contains(t, content, "jwks_url")
				require.Contains(t, content, publisher+"/keys")
				require.NotContains(t, content, "jwt_validation_pubkeys")
			}
			if tt.override != "" {
				require.NotContains(t, content, issuer)
			}
		})
	}
}
