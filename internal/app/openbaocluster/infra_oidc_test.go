package openbaocluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestResolveOIDCRequiresDiscoveryOnlyBeforeSelfInitCompletes(t *testing.T) {
	discoveryError := errors.New("JWKS unavailable")
	for _, tt := range []struct {
		name            string
		selfInitialized bool
		initialized     bool
		markerOwner     string
		wantDiscovery   bool
		wantOwnerError  bool
	}{
		{name: "self-init status records completion", selfInitialized: true},
		{name: "initialized cluster with self-init enabled", initialized: true},
		{name: "owned completion marker precedes status", markerOwner: "cluster-uid"},
		{name: "foreign marker cannot skip bootstrap", markerOwner: "another-uid", wantOwnerError: true},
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
			if tt.markerOwner != "" {
				builder.WithObjects(&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:        resourceidentity.ConfigInitMapName(cluster),
						Namespace:   cluster.Namespace,
						Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: tt.markerOwner},
					},
					Data: map[string]string{constants.OpenBaoConfigFileName: constants.CompletedSelfInitConfig},
				})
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

			_, err := r.resolveOIDC(t.Context(), cluster)
			require.Equal(t, tt.wantDiscovery, called)
			switch {
			case tt.wantOwnerError:
				require.ErrorContains(t, err, "requires OpenBaoCluster owner proof")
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

	oidc, err := r.resolveOIDC(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, []string{"rotated-key"}, oidc.JWKSKeys)
}
