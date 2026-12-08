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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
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

	oidc, err := r.resolveOIDC(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, []string{"rotated-key"}, oidc.JWKSKeys)
}

type selfInitObserverFunc func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)

func (f selfInitObserverFunc) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	return f(ctx, logger, cluster)
}

func TestObserveSelfInitOnOIDCError(t *testing.T) {
	discoveryError := operatorerrors.WithReason(constants.ReasonOIDCBootstrapConfigurationInvalid,
		operatorerrors.WrapPermanentConfig(errors.New("JWKS unavailable")))
	completionError := errors.New("completion write failed")
	for _, tt := range []struct {
		name         string
		owned        bool
		ready        bool
		missing      bool
		refreshError bool
		wantObserve  bool
		writeFails   bool
	}{
		{name: "record completion", owned: true, ready: true, refreshError: true, wantObserve: true},
		{name: "retry a transient completion write despite a permanent discovery error", owned: true, ready: true, refreshError: true, wantObserve: true, writeFails: true},
		{name: "keep observing a workload that is not ready", owned: true, refreshError: true, wantObserve: true},
		{name: "do not observe a missing workload", missing: true, refreshError: true},
		{name: "do not observe a foreign workload", refreshError: true},
		{name: "do not bypass completion marker errors", owned: true, ready: true},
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
			var sts *appsv1.StatefulSet
			if !tt.missing {
				sts = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace}}
				if tt.owned {
					sts.OwnerReferences = []metav1.OwnerReference{
						*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")),
					}
					require.NoError(t, resourceownership.SetOwnerUIDAnnotation(sts, cluster))
				}
			}
			called := false
			r := &infraReconciler{deps: InfraDependencies{
				InitManager: selfInitObserverFunc(func(_ context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
					called = true
					if tt.writeFails {
						return recon.Result{}, operatorerrors.WrapTransientKubernetesAPI(completionError)
					}
					cluster.Status.Initialized = tt.ready
					cluster.Status.SelfInitialized = tt.ready
					return recon.Result{RequeueAfter: constants.RequeueShort}, nil
				}),
			}}
			err := discoveryError
			if tt.refreshError {
				err = oidcRefreshError{err: err}
			}

			result, err := r.observeSelfInitOnOIDCError(t.Context(), logr.Discard(), cluster, sts, err)
			require.Equal(t, tt.wantObserve, called)
			switch {
			case tt.writeFails:
				require.ErrorIs(t, err, completionError)
				require.NotErrorIs(t, err, discoveryError)
				require.True(t, operatorerrors.IsTransient(err))
				retry, handled := workloadResultForError(err, controllerErrorStatus(err), DefaultWorkloadResultPolicy())
				require.True(t, handled)
				require.Positive(t, retry.RequeueAfter)
			case tt.wantObserve && tt.ready:
				require.NoError(t, err)
				require.True(t, cluster.Status.SelfInitialized)
				require.Positive(t, result.RequeueAfter)
			case tt.wantObserve:
				require.ErrorIs(t, err, discoveryError)
				require.False(t, cluster.Status.SelfInitialized)
				require.Zero(t, result.RequeueAfter)
				retry, handled := workloadResultForError(err, controllerErrorStatus(err), DefaultWorkloadResultPolicy())
				require.True(t, handled)
				require.Equal(t, constants.RequeueShort, retry.RequeueAfter)
			default:
				require.ErrorIs(t, err, discoveryError)
				require.False(t, cluster.Status.SelfInitialized)
				require.Zero(t, result.RequeueAfter)
			}
		})
	}
}
