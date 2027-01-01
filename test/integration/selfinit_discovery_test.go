//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	"github.com/kubebao/openbao-operator/internal/service/bootstrap"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

func TestPublishedSelfInitDuringIssuerOutage(t *testing.T) {
	t.Parallel()
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			testSelfInitDiscoveryFailure(t, c, scheme, config, status)
		})
	}
}

func testSelfInitDiscoveryFailure(
	t *testing.T, c client.Client, scheme *runtime.Scheme, config *rest.Config, status int,
) {
	t.Helper()
	typed, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	manager, err := initmanager.NewManager(config, typed, nil, bootstrapPodRaftRuntime{})
	require.NoError(t, err)
	cluster := newMinimalClusterObj(createNamespace(t, ctx, c), "published")
	require.NoError(t, c.Create(ctx, cluster))
	key := client.ObjectKeyFromObject(cluster)
	input := client.ObjectKey{Namespace: key.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}

	outage := errors.New("issuer unavailable")
	unavailable := true
	var duringDiscovery func()
	calls := 0
	cfg := app.RuntimeApplicationsConfig{
		Kubernetes: app.RuntimeKubernetesConfig{
			Client: c, APIReader: c, Scheme: scheme, OperatorNamespace: testDefaultOperatorNS,
		},
		OpenBao: app.RuntimeOpenBaoConfig{InitManager: manager},
		OIDC: app.RuntimeOIDCConfig{RestConfig: config,
			Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
				calls++
				if duringDiscovery != nil {
					duringDiscovery()
				}
				if unavailable {
					return nil, outage
				}
				return &portauth.OIDCConfig{
					IssuerURL: config.Host, OIDCDiscoveryURL: config.Host, OIDCDiscoveryCAPEM: string(config.CAData),
				}, nil
			},
			DiscoveryStatusCode: func(err error) (int, bool) { return status, errors.Is(err, outage) },
		},
	}
	apps := app.NewRuntimeApplications(cfg)
	reconcile := func(wantRetry bool) *api.OpenBaoCluster {
		t.Helper()
		live := &api.OpenBaoCluster{}
		require.NoError(t, c.Get(ctx, key, live))
		result, err := apps.StartPass().ReconcileWorkload(ctx, discardLogger(), live.DeepCopy(), live, nil)
		require.NoError(t, err)
		if wantRetry {
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		} else {
			require.Zero(t, result.RequeueAfter)
		}
		stored := &api.OpenBaoCluster{}
		require.NoError(t, c.Get(ctx, key, stored))
		return stored
	}

	// Discovery still gates the initial publication.
	transient := status == http.StatusServiceUnavailable
	reason := constants.ReasonOIDCBootstrapConfigurationInvalid
	if transient {
		reason = "Error"
	}
	accessDenied := status == http.StatusUnauthorized || status == http.StatusForbidden
	before := reconcile(transient || accessDenied)
	require.NotNil(t, before.Status.Workload.LastError)
	require.Equal(t, reason, before.Status.Workload.LastError.Reason)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &appsv1.StatefulSet{})))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, input, &corev1.ConfigMap{})))
	if accessDenied {
		again := reconcile(true)
		require.Equal(t, before.ResourceVersion, again.ResourceVersion)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &appsv1.StatefulSet{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, input, &corev1.ConfigMap{})))
	}

	unavailable = false
	reconcile(true)
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &sts))
	var original corev1.ConfigMap
	require.NoError(t, c.Get(ctx, input, &original))
	requirePendingSelfInitFiles(t, &sts.Spec.Template.Spec, input.Name)
	require.NotEmpty(t, original.Data[constants.OpenBaoConfigFileName])

	// The requests are live. Keep the error and the delay until the first voter confirms completion.
	unavailable = true
	pending := reconcile(true)
	require.False(t, pending.Status.Initialized || pending.Status.SelfInitialized)
	require.NotNil(t, pending.Status.Workload.LastError)
	require.Equal(t, reason, pending.Status.Workload.LastError.Reason)
	var current corev1.ConfigMap
	require.NoError(t, c.Get(ctx, input, &current))
	require.Equal(t, original.ResourceVersion, current.ResourceVersion)

	voter := createRegisteredBootstrapVoter(t, c, &sts)
	wantCalls := 5
	if accessDenied {
		wantCalls++
	}
	if status == http.StatusForbidden {
		testThrottledSelfInitRead(t, cfg, pending, &original, outage)
		wantCalls++
	}

	// A positive registration cannot retire an input changed during discovery.
	changed := current.DeepCopy()
	duringDiscovery = func() {
		changed.Annotations["example.org/revision"] = "next"
		require.NoError(t, c.Update(ctx, changed))
	}
	stale := reconcile(true)
	require.False(t, stale.Status.Initialized || stale.Status.SelfInitialized)
	require.NoError(t, c.Get(ctx, input, &current))
	require.NotEqual(t, original.ResourceVersion, current.ResourceVersion)
	require.Equal(t, changed.ResourceVersion, current.ResourceVersion)
	require.Equal(t, original.Data, current.Data)

	duringDiscovery = nil
	done := reconcile(true)
	require.True(t, done.Status.Initialized && done.Status.SelfInitialized)
	require.Equal(t, wantCalls, calls)
	require.NoError(t, c.Get(ctx, input, &current))
	require.Equal(t, original.UID, current.UID)
	require.Equal(t, constants.CompletedSelfInitConfig, current.Data[constants.OpenBaoConfigFileName])
	var unchanged appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &unchanged))
	require.Equal(t, sts.ResourceVersion, unchanged.ResourceVersion)
	var originalVoter corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(voter), &originalVoter))
	require.Equal(t, voter.UID, originalVoter.UID)
}

func testThrottledSelfInitRead(
	t *testing.T, cfg app.RuntimeApplicationsConfig, pending *api.OpenBaoCluster, input *corev1.ConfigMap, outage error,
) {
	t.Helper()
	// The initial read goes to the API server. Only the manager's second read fails.
	typed := kubernetesfake.NewClientset()
	throttled := apierrors.NewTooManyRequests("self-init read throttled", 0)
	typed.PrependReactor("get", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		require.Equal(t, input.Namespace, action.GetNamespace())
		get, ok := action.(clienttesting.GetAction)
		require.True(t, ok)
		require.Equal(t, input.Name, get.GetName())
		return true, nil, throttled
	})
	manager, err := initmanager.NewManager(cfg.OIDC.RestConfig, typed, nil, bootstrapPodRaftRuntime{})
	require.NoError(t, err)
	cfg.OpenBao.InitManager = manager
	apps := app.NewRuntimeApplications(cfg)
	var recorded error
	result, err := apps.StartPass().ReconcileWorkload(ctx, discardLogger(), pending, pending.DeepCopy(), func(err error) {
		recorded = err
	})
	require.NoError(t, err)
	require.ErrorIs(t, recorded, throttled)
	require.NotErrorIs(t, recorded, outage)
	require.NotErrorIs(t, recorded, operatorerrors.ErrPermanentConfig)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
	require.Len(t, typed.Actions(), 1)

	stored := &api.OpenBaoCluster{}
	c := cfg.Kubernetes.Client
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pending), stored))
	require.False(t, stored.Status.Initialized || stored.Status.SelfInitialized)
	require.NotNil(t, stored.Status.Workload)
	require.NotNil(t, stored.Status.Workload.LastError)
	last := stored.Status.Workload.LastError
	require.Equal(t, "Error", last.Reason)
	require.Contains(t, last.Message, throttled.Error())
	require.Contains(t, last.Message, pending.Status.Workload.LastError.Message)
	require.Contains(t, last.Message, "403")

	var unchanged corev1.ConfigMap
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(input), &unchanged))
	require.Equal(t, input.UID, unchanged.UID)
	require.Equal(t, input.ResourceVersion, unchanged.ResourceVersion)
}

func TestSelfInitDiscoveryBeforeFirstVoter(t *testing.T) {
	t.Parallel()
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	for _, tt := range []struct {
		name            string
		pending, cached bool
		denial          int
	}{
		{name: "rotated signer", cached: true},
		{name: "outage before publication", cached: true, denial: http.StatusUnauthorized},
		{name: "interrupted publication", pending: true, denial: http.StatusForbidden},
		{name: "interrupted with cached keys", pending: true, cached: true, denial: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalClusterObj(createNamespace(t, ctx, c), "bootstrap")
			require.NoError(t, c.Create(ctx, cluster))
			input := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}
			var before corev1.ConfigMap
			if tt.pending {
				// Stop after the real bootstrap manager writes the requests, before the voter exists.
				_, err := bootstrap.NewManagerWithReaderAndOIDCConfig(c, c, scheme, testDefaultOperatorNS,
					&portauth.OIDCConfig{IssuerURL: config.Host, JWKSKeys: []string{"previous-key"}},
				).PrepareWorkload(ctx, discardLogger(), cluster)
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, input, &before))
				requireIntegrationOwnerProof(t, &before, cluster)
				require.Contains(t, before.Data[constants.OpenBaoConfigFileName], "previous-key")
			}

			denial := tt.denial
			calls := 0
			oidc := app.RuntimeOIDCConfig{RestConfig: config,
				Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
					calls++
					if denial != 0 {
						return nil, &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, StatusCode: denial}
					}
					return &portauth.OIDCConfig{IssuerURL: config.Host, OIDCDiscoveryURL: config.Host,
						OIDCDiscoveryCAPEM: string(config.CAData), JWKSKeys: []string{"current-key"}}, nil
				},
			}
			if tt.cached {
				oidc.Startup.IssuerURL, oidc.Startup.OIDCDiscoveryURL, oidc.Startup.OIDCDiscoveryCAPEM = config.Host, config.Host, string(config.CAData)
				oidc.Startup.JWKSKeys = []string{"startup-key"}
			}
			typed, err := kubernetes.NewForConfig(config)
			require.NoError(t, err)
			manager, err := initmanager.NewManager(config, typed, nil, bootstrapPodRaftRuntime{})
			require.NoError(t, err)
			apps := app.NewRuntimeApplications(app.RuntimeApplicationsConfig{
				Kubernetes: app.RuntimeKubernetesConfig{
					Client: c, APIReader: c, Scheme: scheme, OperatorNamespace: testDefaultOperatorNS,
				},
				OpenBao: app.RuntimeOpenBaoConfig{InitManager: manager},
				OIDC:    oidc,
			})
			key := client.ObjectKeyFromObject(cluster)
			reconcile := func() {
				t.Helper()
				live := &api.OpenBaoCluster{}
				require.NoError(t, c.Get(ctx, key, live))
				previous := calls
				result, err := apps.StartPass().ReconcileWorkload(ctx, discardLogger(), live.DeepCopy(), live, nil)
				require.NoError(t, err)
				require.Equal(t, previous+1, calls)
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
				require.False(t, live.Status.Initialized || live.Status.SelfInitialized)
			}
			if denial != 0 {
				reconcile()
				require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &appsv1.StatefulSet{})))
				var current corev1.ConfigMap
				if tt.pending {
					require.NoError(t, c.Get(ctx, input, &current))
					require.Equal(t, before.ResourceVersion, current.ResourceVersion)
					require.Equal(t, before.Data, current.Data)
				} else {
					require.True(t, apierrors.IsNotFound(c.Get(ctx, input, &current)))
				}
			}

			denial = 0
			reconcile()
			var sts appsv1.StatefulSet
			require.NoError(t, c.Get(ctx, key, &sts))
			requirePendingSelfInitFiles(t, &sts.Spec.Template.Spec, input.Name)
			readKeys := func() *corev1.ConfigMap {
				t.Helper()
				var current corev1.ConfigMap
				require.NoError(t, c.Get(ctx, input, &current))
				content := current.Data[constants.OpenBaoConfigFileName]
				require.Contains(t, content, "jwt_validation_pubkeys")
				require.Contains(t, content, "current-key")
				require.NotContains(t, content, "startup-key")
				require.NotContains(t, content, "previous-key")
				require.NotContains(t, content, "oidc_discovery_url")
				require.NotContains(t, content, "jwks_url")
				require.Contains(t, content, config.Host)
				return &current
			}
			published := readKeys()
			if tt.pending {
				require.Equal(t, before.UID, published.UID)
			}

			// While the first Pod is pending, neither an outage nor a later successful
			// reconciliation may replace the refreshed keys with the startup snapshot.
			denial = http.StatusForbidden
			reconcile()
			require.Equal(t, published.ResourceVersion, readKeys().ResourceVersion)
			denial = 0
			reconcile()
			require.Equal(t, published.UID, readKeys().UID)
		})
	}
}
