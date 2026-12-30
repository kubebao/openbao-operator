package networking

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRestoreTargetClientServicePreservesDualStackSelection(t *testing.T) {
	cluster := newMinimalCluster("recovery", "default")
	cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "request"}
	cluster.Spec.Service = &api.ServiceConfig{
		IPFamilyPolicy: ptr.To(corev1.IPFamilyPolicyRequireDualStack),
		IPFamilies:     []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol},
	}
	m, c := serviceFixture(cluster)
	require.NoError(t, m.Reconcile(t.Context(), logr.Discard(), cluster))
	service := &corev1.Service{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.PublicServiceName(cluster)}, service))
	require.Equal(t, corev1.ServiceTypeClusterIP, service.Spec.Type)
	require.Equal(t, cluster.Spec.Service.IPFamilyPolicy, service.Spec.IPFamilyPolicy)
	require.Equal(t, cluster.Spec.Service.IPFamilies, service.Spec.IPFamilies)
	require.Equal(t, constants.ComponentOpenBaoCluster, service.Spec.Selector[constants.LabelOpenBaoComponent])
}

func TestServicesExcludeHelperPodsAndPreserveWorkloadPools(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		ensure       func(*Manager, context.Context, logr.Logger, *api.OpenBaoCluster) error
		serviceName  func(*api.OpenBaoCluster) string
		selectVoters bool
	}{
		{"headless", (*Manager).ensureHeadlessService, resourceidentity.HeadlessServiceName, true},
		{"public", (*Manager).ensureExternalService, resourceidentity.PublicServiceName, true},
		{"read replicas", (*Manager).ensureReadReplicaService, resourceidentity.ReadReplicaServiceName, false},
		{"all-node metrics", (*Manager).ensureMetricsService, metricsServiceName, true},
		{"ACME", (*Manager).ensureACMEChallengeService, resourceidentity.ACMEServiceName, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := newMinimalCluster("backend-test", "default")
			cluster.Spec.Service = &api.ServiceConfig{}
			cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1,
				Service: &api.ReadReplicaServiceConfig{Enabled: true}}
			cluster.Spec.Observability = &api.ObservabilityConfig{
				Metrics: &api.MetricsConfig{Enabled: true, ScrapeProfile: metricsScrapeProfileAllNode}}
			cluster.Spec.TLS.Mode = api.TLSModeACME
			cluster.Spec.TLS.ACME = &api.ACMEConfig{
				DirectoryURL: "https://acme.example.test/directory", Domains: []string{"bao.example.test"},
			}
			m, c := serviceFixture(cluster)
			require.NoError(t, tt.ensure(m, t.Context(), logr.Discard(), cluster))
			svc := &corev1.Service{}
			require.NoError(t, c.Get(t.Context(),
				client.ObjectKey{Namespace: cluster.Namespace, Name: tt.serviceName(cluster)}, svc))
			selector := labels.SelectorFromSet(svc.Spec.Selector)
			for _, pool := range []string{
				constants.LabelValueOpenBaoWorkloadPoolVoter, constants.LabelValueOpenBaoWorkloadPoolReadReplica,
			} {
				server := resourceidentity.PodSelectorLabelsForPool(cluster, pool)
				server[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
				want := tt.selectVoters || pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica
				require.Equal(t, want, selector.Matches(labels.Set(server)), "server pool %s", pool)
			}
			for _, component := range []string{"upgrade", "backup", "restore", "upgrade-snapshot", "autopilot"} {
				helper := resourceidentity.Labels(cluster)
				helper[constants.LabelOpenBaoComponent] = component
				require.False(t, selector.Matches(labels.Set(helper)), "helper component %s", component)
			}
		})
	}
}

func TestClientServiceFamilyValidationRequiresSuccessfulLiveRead(t *testing.T) {
	cluster := newMinimalCluster("family-reader", "default")
	cluster.Spec.Service = &api.ServiceConfig{IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}}
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster).WithReturnManagedFields().Build()
	failure := errors.New("service read unavailable")
	reader := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return failure
		},
	}).Build()
	manager := NewManagerWithReader(c, reader, testScheme, "operators", constants.PlatformKubernetes)
	require.ErrorIs(t, manager.ensureExternalService(t.Context(), logr.Discard(), cluster), failure)
	err := c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.PublicServiceName(cluster)}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err), "a failed live read must not allow an apply")
}

func TestClientServicesPreservePrimaryIPFamily(t *testing.T) {
	t.Parallel()
	for _, pool := range []struct {
		name   string
		ensure func(*Manager, context.Context, logr.Logger, *api.OpenBaoCluster) error
		key    func(*api.OpenBaoCluster) string
	}{
		{"main", (*Manager).ensureExternalService, resourceidentity.PublicServiceName},
		{"read", (*Manager).ensureReadReplicaService, resourceidentity.ReadReplicaServiceName},
	} {
		for _, tt := range []struct {
			name     string
			existing []corev1.IPFamily
			desired  []corev1.IPFamily
			reject   bool
		}{
			{"new Service", nil, []corev1.IPFamily{corev1.IPv6Protocol}, false},
			{"retain defaults", []corev1.IPFamily{corev1.IPv4Protocol}, nil, false},
			{"add secondary", []corev1.IPFamily{corev1.IPv4Protocol}, []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}, false},
			{"remove secondary", []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}, []corev1.IPFamily{corev1.IPv6Protocol}, false},
			{"change IPv4 primary", []corev1.IPFamily{corev1.IPv4Protocol}, []corev1.IPFamily{corev1.IPv6Protocol}, true},
			{"change IPv6 primary", []corev1.IPFamily{corev1.IPv6Protocol}, []corev1.IPFamily{corev1.IPv4Protocol}, true},
			{"swap dual-stack primary", []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}, []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}, true},
		} {
			t.Run(pool.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				cluster := newMinimalCluster("primary-family", "default")
				configure := func(families []corev1.IPFamily) {
					policy := ptr.To(corev1.IPFamilyPolicyPreferDualStack)
					cluster.Spec.Service = &api.ServiceConfig{IPFamilyPolicy: policy, IPFamilies: families}
					cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1,
						Service: &api.ReadReplicaServiceConfig{Enabled: true, IPFamilyPolicy: policy, IPFamilies: families}}
				}
				manager, c := serviceFixture(cluster)
				if tt.existing != nil {
					configure(tt.existing)
					require.NoError(t, pool.ensure(manager, t.Context(), logr.Discard(), cluster))
				}
				configure(tt.desired)
				err := pool.ensure(manager, t.Context(), logr.Discard(), cluster)
				if !tt.reject {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "primary IP family")
				service := &corev1.Service{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: pool.key(cluster)}, service))
				require.Equal(t, tt.existing, service.Spec.IPFamilies)
			})
		}
	}
}

func TestServiceIPFamilies(t *testing.T) {
	for _, tt := range []struct {
		name     string
		policy   *corev1.IPFamilyPolicy
		families []corev1.IPFamily
	}{
		{name: "Kubernetes defaults"},
		{name: "IPv6 single stack", policy: ptr.To(corev1.IPFamilyPolicySingleStack), families: []corev1.IPFamily{corev1.IPv6Protocol}},
		{name: "IPv4 primary dual stack", policy: ptr.To(corev1.IPFamilyPolicyRequireDualStack), families: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}},
		{name: "IPv6 primary dual stack", policy: ptr.To(corev1.IPFamilyPolicyPreferDualStack), families: []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("families", "default")
			cluster.Spec.Service = &api.ServiceConfig{IPFamilyPolicy: tt.policy, IPFamilies: tt.families}
			cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{
				Replicas: 1,
				Service:  &api.ReadReplicaServiceConfig{Enabled: true, IPFamilyPolicy: tt.policy, IPFamilies: tt.families},
			}
			m, c := serviceFixture(cluster)
			ctx := context.Background()
			if err := m.ensureHeadlessService(ctx, logr.Discard(), cluster); err != nil {
				t.Fatal(err)
			}
			if err := m.ensureExternalService(ctx, logr.Discard(), cluster); err != nil {
				t.Fatal(err)
			}
			if err := m.ensureReadReplicaService(ctx, logr.Discard(), cluster); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{resourceidentity.PublicServiceName(cluster), resourceidentity.ReadReplicaServiceName(cluster)} {
				service := &corev1.Service{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, service); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(service.Spec.IPFamilyPolicy, tt.policy) || !reflect.DeepEqual(service.Spec.IPFamilies, tt.families) {
					t.Fatalf("Service %s IP family configuration = %v / %v, want %v / %v", name, service.Spec.IPFamilyPolicy, service.Spec.IPFamilies, tt.policy, tt.families)
				}
			}
			peerService := &corev1.Service{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, peerService); err != nil {
				t.Fatal(err)
			}
			if peerService.Spec.IPFamilyPolicy == nil || *peerService.Spec.IPFamilyPolicy != corev1.IPFamilyPolicyPreferDualStack {
				t.Fatalf("peer discovery policy = %v, want PreferDualStack", peerService.Spec.IPFamilyPolicy)
			}
		})
	}
}
