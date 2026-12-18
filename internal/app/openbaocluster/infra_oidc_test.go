package openbaocluster

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func TestResolveOIDCRequiresDiscoveryOnlyBeforeSelfInitCompletes(t *testing.T) {
	discoveryError := errors.New("JWKS unavailable")
	for _, tt := range []struct {
		name            string
		selfInitialized bool
		initialized     bool
		marker          bool
		modifyMarker    func(*corev1.ConfigMap)
		wantDiscovery   bool
		wantOwnerError  bool
	}{
		{name: "self-init status records completion", selfInitialized: true},
		{name: "initialized cluster with self-init enabled", initialized: true},
		{name: "owned completion marker precedes status", marker: true},
		{name: "owned legacy completion marker", marker: true, modifyMarker: func(cm *corev1.ConfigMap) {
			cm.Annotations = nil
		}},
		{name: "foreign marker cannot skip bootstrap", marker: true, wantOwnerError: true, modifyMarker: func(cm *corev1.ConfigMap) {
			cm.Annotations[constants.AnnotationOpenBaoOwnerUID] = "another-uid"
		}},
		{name: "controller reference alone is not completion proof", marker: true, wantOwnerError: true, modifyMarker: func(cm *corev1.ConfigMap) {
			cm.Annotations = nil
			cm.Labels = nil
		}},
		{name: "owner annotation alone is not completion proof", marker: true, wantOwnerError: true, modifyMarker: func(cm *corev1.ConfigMap) {
			cm.OwnerReferences = nil
		}},
		{name: "pending bootstrap still requires discovery", wantDiscovery: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "cluster-uid"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
					},
				},
			}
			cluster.Status.SelfInitialized = tt.selfInitialized
			cluster.Status.Initialized = tt.initialized

			builder := fake.NewClientBuilder()
			if tt.marker {
				marker := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:        resourceidentity.ConfigInitMapName(cluster),
						Namespace:   cluster.Namespace,
						Labels:      resourceidentity.Labels(cluster),
						Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
						OwnerReferences: []metav1.OwnerReference{
							*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")),
						},
					},
					Data: map[string]string{constants.OpenBaoConfigFileName: constants.CompletedSelfInitConfig},
				}
				if tt.modifyMarker != nil {
					tt.modifyMarker(marker)
				}
				builder.WithObjects(marker)
			}
			called := false
			r := &infraReconciler{deps: InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{APIReader: builder.Build()},
				OIDC: InfraOIDCRuntime{
					RestConfig:  &rest.Config{},
					OIDCIssuer:  "https://issuer.example",
					OIDCJWTKeys: []string{"startup-key"},
					DiscoverOIDCConfig: func(context.Context, *rest.Config) (*OIDCConfig, error) {
						called = true
						return nil, discoveryError
					},
				},
			}}

			oidc, err := r.resolveOIDC(t.Context(), cluster)
			require.Equal(t, tt.wantDiscovery, called)
			switch {
			case tt.wantOwnerError:
				require.ErrorContains(t, err, "requires managed controller owner")
				require.Nil(t, oidc)
			case tt.wantDiscovery:
				require.ErrorIs(t, err, discoveryError)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestResolveOIDCRefreshesStaticKeysForPendingSelfInit(t *testing.T) {
	const issuer = "https://issuer.example"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "new-bao", Namespace: "tenant", UID: "new-cluster-uid"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
			},
		},
	}
	r := &infraReconciler{deps: InfraDependencies{
		Kubernetes: InfraKubernetesRuntime{APIReader: fake.NewClientBuilder().Build()},
		OIDC: InfraOIDCRuntime{
			RestConfig:  &rest.Config{},
			OIDCIssuer:  issuer,
			OIDCJWTKeys: []string{"startup-key"},
			DiscoverOIDCConfig: func(context.Context, *rest.Config) (*OIDCConfig, error) {
				return &OIDCConfig{IssuerURL: issuer, JWKSKeys: []string{"rotated-key"}}, nil
			},
		},
	}}

	for _, tt := range []struct {
		name, discoveryURL, discoveryCA, jwksURL, wantKey string
		restore, publicJWKS                               bool
	}{
		{name: "keys only", wantKey: "rotated-key"},
		{name: "API CA with observed keys", discoveryURL: issuer, discoveryCA: "test-ca", wantKey: "rotated-key"},
		{name: "fresh restore uses observed keys", discoveryURL: issuer, restore: true, wantKey: "rotated-key"},
		{name: "issuer discovery remains dynamic", discoveryURL: issuer, wantKey: "startup-key"},
		{name: "separate verified key host stays dynamic", jwksURL: "https://other.example/keys", publicJWKS: true, wantKey: "startup-key"},
		{name: "other host without verified trust", jwksURL: "https://other.example/keys", wantKey: "rotated-key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target := cluster.DeepCopy()
			if tt.restore {
				target.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "restore"}
			}
			r.deps.OIDC.OIDCDiscoveryURL = tt.discoveryURL
			r.deps.OIDC.OIDCDiscoveryCAPEM = tt.discoveryCA
			r.deps.OIDC.OIDCJWKSURL = tt.jwksURL
			r.deps.OIDC.UsePublicJWKS = tt.publicJWKS
			oidc, err := r.resolveOIDC(t.Context(), target)
			require.NoError(t, err)
			require.Equal(t, []string{tt.wantKey}, oidc.JWKSKeys)
			require.Equal(t, tt.publicJWKS, oidcConfigForInfraManager(oidc).UsePublicJWKS)
		})
	}
}

func TestInfraReconcileKeepsPendingBootstrapConfigWhenDiscoveryFails(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "cluster-uid"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileDevelopment,
			Version:  "2.5.0",
			Image:    "openbao/openbao:2.5.0",
			Replicas: 1,
			InitContainer: &openbaov1alpha1.InitContainerConfig{
				Image: "openbao-init:test",
			},
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
			},
		},
	}
	owner := *metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
	replicas := int32(1)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{owner}},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
	}
	bootstrap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: resourceidentity.ConfigInitMapName(cluster), Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{owner}},
		Data:       map[string]string{constants.OpenBaoConfigFileName: "pending self-init configuration"},
	}
	require.NoError(t, resourceownership.SetOwnerUIDAnnotation(sts, cluster))
	require.NoError(t, resourceownership.SetOwnerUIDAnnotation(bootstrap, cluster))
	k8sClient := fake.NewClientBuilder().WithObjects(sts, bootstrap).Build()
	discoveryErr := errors.New("JWKS unavailable")
	r := &infraReconciler{deps: InfraDependencies{
		Kubernetes: InfraKubernetesRuntime{Client: k8sClient},
		OIDC: InfraOIDCRuntime{
			RestConfig: &rest.Config{},
			DiscoverOIDCConfig: func(context.Context, *rest.Config) (*OIDCConfig, error) {
				return nil, discoveryErr
			},
		},
	}}

	_, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, discoveryErr)
	require.False(t, cluster.Status.Initialized)
	require.False(t, cluster.Status.SelfInitialized)

	got := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(bootstrap), got))
	require.Equal(t, bootstrap.Data, got.Data)
}
