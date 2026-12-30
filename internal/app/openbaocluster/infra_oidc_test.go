package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func TestInitialDiscoveryFailurePolicy(t *testing.T) {
	const retry = 5 * time.Second
	for _, tt := range []struct {
		name     string
		endpoint portauth.DiscoveryEndpoint
		status   int
		delay    time.Duration
		advice   string
		cause    error
	}{
		{"issuer authentication", portauth.KubernetesIssuer, http.StatusUnauthorized, retry, "authentication", nil},
		{"key authentication", portauth.ExternalJWKS, http.StatusUnauthorized, retry, "authentication", nil},
		{"issuer authorization", portauth.KubernetesIssuer, http.StatusForbidden, retry, "RBAC", nil},
		{"API keys", portauth.KubernetesJWKS, http.StatusForbidden, retry, "RBAC", nil},
		{"fallback", portauth.KubernetesJWKSFallback, http.StatusForbidden, retry, "RBAC", nil},
		{"external keys", portauth.ExternalJWKS, http.StatusForbidden, retry, "access policy", nil},
		{"rediscovered keys", portauth.RediscoveredJWKS, http.StatusForbidden, retry, "access policy", nil},
		{"unidentified endpoint", 0, http.StatusForbidden, retry, "access policy", nil},
		{"not found", portauth.ExternalJWKS, http.StatusNotFound, 0, "HTTP 404", nil},
		{"throttled", portauth.ExternalJWKS, http.StatusTooManyRequests, retry, "HTTP 429", nil},
		{"unavailable", portauth.ExternalJWKS, http.StatusServiceUnavailable, retry, "HTTP 503", nil},
		{"invalid API", portauth.KubernetesIssuer, 0, 0, "HTTPS", portauth.ErrDiscoveryServerInvalid},
		{"invalid keys", portauth.ExternalJWKS, 0, 0, "invalid content", fmt.Errorf("%w: private response", portauth.ErrDiscoveryContentInvalid)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failure := &portauth.DiscoveryError{Endpoint: tt.endpoint, StatusCode: tt.status, Err: tt.cause}
			r := &infraReconciler{}
			result, err := retryInitialDiscovery(r.oidcDiscoveryError(fmt.Errorf("private URL: %w", failure)))
			require.ErrorIs(t, err, failure)
			last := controllerErrorStatus(err)
			handled, ok := workloadResultForError(err, last, DefaultWorkloadResultPolicy())
			require.True(t, ok)
			require.Equal(t, tt.delay, earlierRetry(handled, result).RequeueAfter)
			require.Contains(t, last.Message, tt.endpoint.String())
			require.Contains(t, last.Message, tt.advice)
			require.Equal(t, tt.advice == "RBAC", strings.Contains(last.Message, "RBAC"))
			require.NotContains(t, last.Message, "private")
			if tt.delay == 0 {
				assertOIDCBootstrapConfigurationError(t, err)
			}
		})
	}
}

func TestInitialDiscoveryInterruptedResponse(t *testing.T) {
	for _, tt := range []struct {
		endpoint portauth.DiscoveryEndpoint
		cause    error
		status   int
		delay    time.Duration
	}{
		{portauth.KubernetesIssuer, io.ErrUnexpectedEOF, 0, infraRequeueShort},
		{portauth.ExternalJWKS, context.DeadlineExceeded, 0, infraRequeueShort},
		{portauth.KubernetesJWKSFallback, io.EOF, 0, infraRequeueShort},
		{portauth.KubernetesJWKS, io.ErrUnexpectedEOF, http.StatusNotFound, 0},
		{portauth.RediscoveredJWKS, io.ErrUnexpectedEOF, http.StatusServiceUnavailable, infraRequeueShort},
	} {
		t.Run(tt.endpoint.String(), func(t *testing.T) {
			failure := &portauth.DiscoveryError{
				Endpoint: tt.endpoint, StatusCode: tt.status,
				Err: fmt.Errorf("%w: private response: %w", portauth.ErrDiscoveryContentInvalid, tt.cause),
			}
			r := &infraReconciler{}
			result, err := retryInitialDiscovery(r.oidcDiscoveryError(fmt.Errorf("discover: %w", failure)))
			require.ErrorIs(t, err, tt.cause)
			last := controllerErrorStatus(err)
			handled, ok := workloadResultForError(err, last, DefaultWorkloadResultPolicy())
			require.True(t, ok)
			require.Equal(t, tt.delay, earlierRetry(handled, result).RequeueAfter)
			require.NotContains(t, last.Message, "private")
			if tt.delay == 0 {
				assertOIDCBootstrapConfigurationError(t, err)
			} else {
				require.NotEqual(t, constants.ReasonOIDCBootstrapConfigurationInvalid, last.Reason)
			}
		})
	}
}

func TestResolveOIDCRequiresDiscoveryOnlyBeforeSelfInitCompletes(t *testing.T) {
	testResolveOIDCCompletion(t, false)
}

func TestResolveOIDCConfiguredCAStopsAtCompletion(t *testing.T) {
	testResolveOIDCCompletion(t, true)
}

func testResolveOIDCCompletion(t *testing.T, configuredCA bool) {
	t.Helper()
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
				OIDC: RuntimeOIDCConfig{
					RestConfig: &rest.Config{},
					Startup:    portauth.OIDCConfig{IssuerURL: "https://issuer.example", JWKSKeys: []string{"startup-key"}},
					Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
						called = true
						return nil, discoveryError
					},
				},
			}}

			if configuredCA {
				r.deps.OIDC.Startup.OIDCDiscoveryURL = "https://kubernetes.default.svc"
				r.deps.OIDC.Startup.OIDCDiscoveryCAPEM = "configured-ca"
			}
			oidc, _, err := r.resolveOIDC(t.Context(), cluster)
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
	denied := &portauth.DiscoveryError{Endpoint: portauth.ExternalJWKS, StatusCode: http.StatusForbidden}
	calls := 0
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
		OIDC: RuntimeOIDCConfig{
			RestConfig: &rest.Config{},
			Startup:    portauth.OIDCConfig{IssuerURL: issuer, JWKSKeys: []string{"startup-key"}},
			Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
				calls++
				if calls == 1 {
					return nil, denied
				}
				return &portauth.OIDCConfig{IssuerURL: issuer, JWKSKeys: []string{"rotated-key"}}, nil
			},
		},
	}}

	// A prior API fallback at startup does not authorize publishing stale keys.
	oidc, published, err := r.resolveOIDC(t.Context(), cluster)
	require.ErrorIs(t, err, denied)
	require.Nil(t, oidc)
	require.Nil(t, published)
	retry, cause := retryInitialDiscovery(err)
	require.ErrorIs(t, cause, denied)
	require.Equal(t, infraRequeueShort, retry.RequeueAfter)

	oidc, published, err = r.resolveOIDC(t.Context(), cluster)
	require.NoError(t, err)
	require.Nil(t, published)
	require.Equal(t, 2, calls)
	require.Equal(t, issuer, oidc.IssuerURL)
	require.Equal(t, []string{"rotated-key"}, oidc.JWKSKeys)
}

func TestResolveOIDCRefreshesConfiguredCAKeys(t *testing.T) {
	const issuer = "https://issuer.example"
	const discovery = "https://kubernetes.default.svc"
	const publisher = "https://publisher.example/keys"
	for _, tt := range []struct {
		name, discoveryURL, discoveryCA, jwksURL, jwksCA string
		restore, refresh                                 bool
	}{
		{name: "discovery with CA", discoveryURL: discovery, discoveryCA: "ca", refresh: true},
		{name: "dynamic discovery", discoveryURL: discovery},
		{name: "dynamic JWKS with CA", jwksURL: publisher, jwksCA: "ca"},
		{name: "dynamic JWKS takes precedence over static keys", discoveryURL: discovery, discoveryCA: "ca",
			jwksURL: publisher, jwksCA: "ca"},
		{name: "same issuer JWKS takes precedence over static keys", discoveryURL: discovery, discoveryCA: "ca",
			jwksURL: issuer + "/keys"},
		{name: "cross-origin JWKS leaves static keys", discoveryURL: discovery, discoveryCA: "ca",
			jwksURL: publisher, refresh: true},
		{name: "fresh restore with JWKS CA", jwksURL: publisher, jwksCA: "ca", restore: true, refresh: true},
		{name: "fresh restore with discovery CA", discoveryURL: discovery, discoveryCA: "ca", restore: true, refresh: true},
		{name: "fresh restore without configured CA", discoveryURL: discovery, restore: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "new-bao", Namespace: "tenant", UID: "cluster-uid"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{SelfInit: &openbaov1alpha1.SelfInitConfig{
					Enabled: true, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
				}},
			}
			if tt.restore {
				cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "source"}
			}
			calls := 0
			r := &infraReconciler{deps: InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{APIReader: fake.NewClientBuilder().Build()},
				OIDC: RuntimeOIDCConfig{
					RestConfig: &rest.Config{}, Startup: portauth.OIDCConfig{IssuerURL: issuer, JWKSKeys: []string{"startup-key"},
						OIDCDiscoveryURL: tt.discoveryURL, OIDCDiscoveryCAPEM: tt.discoveryCA,
						JWKSURL: tt.jwksURL, JWKSCAPEM: tt.jwksCA},
					Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
						calls++
						return &portauth.OIDCConfig{IssuerURL: issuer, JWKSKeys: []string{"current-key"}}, nil
					},
				},
			}}
			got, _, err := r.resolveOIDC(t.Context(), cluster)
			require.NoError(t, err)
			if tt.refresh {
				require.Equal(t, []string{"current-key"}, got.JWKSKeys)
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
				require.Equal(t, tt.discoveryURL, got.OIDCDiscoveryURL)
				require.Equal(t, tt.jwksURL, got.JWKSURL)
				require.Equal(t, tt.jwksCA, got.JWKSCAPEM)
				require.Equal(t, []string{"startup-key"}, got.JWKSKeys)
				got.JWKSKeys[0] = "changed by a later consumer"
			}
			require.Equal(t, []string{"startup-key"}, r.deps.OIDC.Startup.JWKSKeys)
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
	denied := &portauth.DiscoveryError{Endpoint: portauth.ExternalJWKS, StatusCode: http.StatusForbidden}
	for _, tt := range []struct {
		name    string
		objects []client.Object
		failure error
	}{
		{"unavailable", []client.Object{sts, bootstrap}, errors.New("JWKS unavailable")},
		{"published without voter", []client.Object{bootstrap}, denied},
		{"voter without request", []client.Object{sts}, denied},
		{"published without recovery manager", []client.Object{sts, bootstrap}, denied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(tt.objects...).Build()
			r := &infraReconciler{deps: InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{Client: c},
				OIDC: RuntimeOIDCConfig{
					RestConfig: &rest.Config{},
					Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
						return nil, tt.failure
					},
				},
			}}
			current := cluster.DeepCopy()
			result, err := r.Reconcile(t.Context(), logr.Discard(), current)
			require.ErrorIs(t, err, tt.failure)
			require.Zero(t, result.RequeueAfter)
			require.False(t, isInitialDiscoveryRetry(err))
			require.False(t, current.Status.Initialized || current.Status.SelfInitialized)

			for _, obj := range tt.objects {
				got := obj.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), got))
				require.Equal(t, obj, got)
			}
		})
	}
}

func TestPendingSelfInitRequiresManagedInput(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "owner"},
	}
	input := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ConfigInitMapName(cluster), Namespace: cluster.Namespace, UID: "pending", ResourceVersion: "3",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Data: map[string]string{constants.OpenBaoConfigFileName: "pending self-init configuration"},
	}
	require.NoError(t, resourceownership.SetOwnerUIDAnnotation(input, cluster))
	for _, tt := range []struct {
		name   string
		change func(*corev1.ConfigMap)
	}{
		{"deleting", func(cm *corev1.ConfigMap) { now := metav1.Now(); cm.DeletionTimestamp = &now }},
		{"no UID", func(cm *corev1.ConfigMap) { cm.UID = "" }},
		{"no version", func(cm *corev1.ConfigMap) { cm.ResourceVersion = "" }},
		{"no controller", func(cm *corev1.ConfigMap) { cm.OwnerReferences = nil }},
		{"foreign controller", func(cm *corev1.ConfigMap) { cm.OwnerReferences[0].UID = "foreign-owner" }},
		{"no owner annotation", func(cm *corev1.ConfigMap) { cm.Annotations = nil }},
		{"wrong owner annotation", func(cm *corev1.ConfigMap) { cm.Annotations[constants.AnnotationOpenBaoOwnerUID] = "different-owner" }},
		{"empty payload", func(cm *corev1.ConfigMap) { cm.Data[constants.OpenBaoConfigFileName] = " " }},
		{"extra payload", func(cm *corev1.ConfigMap) { cm.Data["extra"] = "unexpected" }},
		{"binary payload", func(cm *corev1.ConfigMap) { cm.BinaryData = map[string][]byte{"binary": {1}} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cm := input.DeepCopy()
			tt.change(cm)
			before := cm.DeepCopy()
			r := &infraReconciler{}
			denied := &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, StatusCode: http.StatusForbidden}
			result, err := r.handleOIDCFailure(t.Context(), logr.Discard(), cluster, nil, cm, r.oidcDiscoveryError(denied))
			require.ErrorIs(t, err, denied)
			require.False(t, isInitialDiscoveryRetry(err))
			require.Zero(t, result.RequeueAfter)
			require.Equal(t, before, cm)
		})
	}
}

func TestSelfInitRecoveryRequiresCurrentCluster(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	observed := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "original", Generation: 4},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{SelfInit: &openbaov1alpha1.SelfInitConfig{
			Enabled: true, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
		}},
	}
	for _, tc := range []struct {
		name    string
		change  func(*openbaov1alpha1.OpenBaoCluster)
		current bool
	}{
		{name: "unrelated status update", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.ResourceVersion = "12" }, current: true},
		{name: "replacement", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.UID = "replacement-cluster" }},
		{name: "spec edit", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.Generation++ }},
		{name: "disabled", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.SelfInit = nil }},
		{name: "already initialized", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.Initialized = true }},
		{name: "completion recorded", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.SelfInitialized = true }},
		{name: "paused", change: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Paused = true }},
		{name: "break glass", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true}
		}},
		{name: "restore hold", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "active"}
		}},
		{name: "new restore target", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "new-restore"}
		}},
		{name: "deleting", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			now := metav1.Now()
			c.DeletionTimestamp = &now
			c.Finalizers = []string{"example.org/final"}
		}},
		{name: "restore", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationRestore}
		}},
		{name: "revision changed", change: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: "blue"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := observed.DeepCopy()
			tc.change(live)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
			r := &infraReconciler{deps: InfraDependencies{Kubernetes: InfraKubernetesRuntime{APIReader: reader}}}
			current, err := r.selfInitStillCurrent(t.Context(), observed, observed.Name)
			require.NoError(t, err)
			require.Equal(t, tc.current, current)
		})
	}
}
