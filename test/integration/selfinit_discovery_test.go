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
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

func TestPublishedSelfInitDuringIssuerOutage(t *testing.T) {
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable} {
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
	apps := app.NewRuntimeApplications(app.RuntimeApplicationsConfig{
		Kubernetes: app.RuntimeKubernetesConfig{
			Client: c, APIReader: c, Scheme: scheme, RestConfig: config, OperatorNamespace: testDefaultOperatorNS,
		},
		OpenBao: app.RuntimeOpenBaoConfig{InitManager: manager},
		OIDC: app.RuntimeOIDCConfig{
			Discover: func(context.Context, *rest.Config) (*app.OIDCConfig, error) {
				calls++
				if duringDiscovery != nil {
					duringDiscovery()
				}
				if unavailable {
					return nil, outage
				}
				return &app.OIDCConfig{
					IssuerURL: config.Host, OIDCDiscoveryURL: config.Host, OIDCDiscoveryCAPEM: string(config.CAData),
				}, nil
			},
			DiscoveryStatusCode: func(err error) (int, bool) { return status, errors.Is(err, outage) },
		},
	})
	reconcile := func(wantRetry bool) *api.OpenBaoCluster {
		t.Helper()
		live := &api.OpenBaoCluster{}
		require.NoError(t, c.Get(ctx, key, live))
		result, err := apps.ReconcileWorkload(ctx, discardLogger(), live.DeepCopy(), live, nil)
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
	before := reconcile(transient)
	require.NotNil(t, before.Status.Workload.LastError)
	require.Equal(t, reason, before.Status.Workload.LastError.Reason)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &appsv1.StatefulSet{})))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, input, &corev1.ConfigMap{})))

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
	require.Equal(t, 5, calls)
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
