package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func TestWorkloadRetriesDiscoveryBeforePublication(t *testing.T) {
	testWorkloadRetriesDiscovery(t, false)
}

func TestWorkloadRetriesDiscoveryWithPendingConfigMap(t *testing.T) {
	testWorkloadRetriesDiscovery(t, true)
}

func testWorkloadRetriesDiscovery(t *testing.T, pending bool) {
	t.Helper()
	scheme := newOpenBaoClusterTestScheme(t)
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "original", ResourceVersion: "1"},
		Spec: api.OpenBaoClusterSpec{
			Profile: api.ProfileDevelopment, Version: "2.5.0", Image: "openbao/openbao:2.5.0", Replicas: 1,
			InitContainer: &api.InitContainerConfig{Image: "openbao-init:test"},
			SelfInit:      &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).Build()
	recorder := events.NewFakeRecorder(10)
	var failure *portauth.DiscoveryError
	calls := 0
	infra := app.NewInfraReconciler(app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{Client: c, APIReader: c, Scheme: scheme},
		Events:     app.InfraEventRuntime{Recorder: recorder},
		OIDC: app.RuntimeOIDCConfig{
			RestConfig: &rest.Config{}, DiscoveryStatusCode: portauth.DiscoveryStatusCode,
			Startup: portauth.OIDCConfig{IssuerURL: "https://issuer.example", JWKSKeys: []string{"stale-startup-key"}},
			Discover: func(context.Context, *rest.Config, string) (*portauth.OIDCConfig, error) {
				calls++
				return nil, fmt.Errorf("https://private.example/path?query=secret: %w", failure)
			},
		},
	})
	r := &lifecycleReconciler{parent: &OpenBaoClusterReconciler{
		Client: c, Applications: app.NewApplications(app.ApplicationsConfig{
			Client: c, APIReader: c, WorkloadReconcilers: []app.SubReconciler{infra},
			WorkloadPolicy: app.DefaultWorkloadResultPolicy(),
		}),
	}}
	key := client.ObjectKeyFromObject(cluster)
	input := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}
	var original corev1.ConfigMap
	if pending {
		original = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: input.Name, Namespace: input.Namespace, UID: "pending",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
				Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			},
			Data: map[string]string{constants.OpenBaoConfigFileName: "pending self-init configuration"},
		}
		require.NoError(t, c.Create(t.Context(), &original))
		require.NotEmpty(t, original.ResourceVersion)
	}
	reconcile := func() *api.ControllerErrorStatus {
		t.Helper()
		var recorded error
		result, err := r.reconcileWorkload(t.Context(), logr.Discard(), cluster, r.parent.Applications.StartPass(), func(err error) { recorded = err })
		require.NoError(t, err)
		require.Equal(t, 5*time.Second, result.RequeueAfter)
		require.ErrorIs(t, recorded, failure)
		last := cluster.Status.Workload.LastError
		require.NotNil(t, last)
		require.Equal(t, constants.ReasonOIDCBootstrapConfigurationInvalid, last.Reason)
		require.Equal(t, recorded.Error(), last.Message)
		require.Contains(t, last.Message, "Retrying discovery in 5s")
		require.NotContains(t, last.Message, "private")
		require.NotContains(t, last.Message, "secret")
		require.False(t, cluster.Status.Initialized || cluster.Status.SelfInitialized)
		require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &appsv1.StatefulSet{})))
		if pending {
			var current corev1.ConfigMap
			require.NoError(t, c.Get(t.Context(), input, &current))
			require.Equal(t, original, current)
		} else {
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), input, &corev1.ConfigMap{})))
		}
		require.Empty(t, recorder.Events)
		return last
	}

	failure = &portauth.DiscoveryError{Endpoint: portauth.ExternalJWKS, StatusCode: http.StatusForbidden, Err: errors.New("private body")}
	first := reconcile()
	require.Contains(t, first.Message, "external JWKS publisher returned HTTP 403")
	require.NotContains(t, first.Message, "RBAC")

	// Advance from an earlier observation without relying on wall-clock precision.
	require.NoError(t, c.Get(t.Context(), key, cluster))
	earlier := metav1.NewTime(time.Unix(1, 0))
	cluster.Status.Workload.LastError.At = &earlier
	version := cluster.ResourceVersion
	require.Equal(t, &earlier, reconcile().At)
	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), key, &stored))
	require.Equal(t, version, stored.ResourceVersion)

	failure = &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, StatusCode: http.StatusForbidden}
	changed := reconcile()
	require.True(t, changed.At.After(earlier.Time))
	require.Contains(t, changed.Message, "Kubernetes API issuer discovery returned HTTP 403")
	require.Contains(t, changed.Message, "RBAC")

	require.NoError(t, c.Get(t.Context(), key, cluster))
	failure = &portauth.DiscoveryError{Endpoint: portauth.KubernetesIssuer, StatusCode: http.StatusUnauthorized}
	require.Contains(t, reconcile().Message, "HTTP 401")
	require.Equal(t, 4, calls)
}
