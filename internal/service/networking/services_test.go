package networking

import (
	"context"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
			cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{IPFamilyPolicy: tt.policy, IPFamilies: tt.families}
			cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 1,
				Service:  &openbaov1alpha1.ReadReplicaServiceConfig{Enabled: true, IPFamilyPolicy: tt.policy, IPFamilies: tt.families},
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster).WithReturnManagedFields().Build()
			m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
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
			for _, name := range []string{externalServiceName(cluster), resourceidentity.ReadReplicaServiceName(cluster)} {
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

func TestEnsureExternalService_UsesSharedClientSelector(t *testing.T) {
	cluster := newMinimalCluster("svc-test", "default")
	cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 2}

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.ensureExternalService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureExternalService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      externalServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get external Service: %v", err)
	}

	if _, ok := service.Spec.Selector[constants.LabelOpenBaoWorkloadPool]; ok {
		t.Fatalf("did not expect external Service selector to pin a workload pool")
	}
}

func TestRollingServicesRemovePreviousVoterSelectors(t *testing.T) {
	for _, tt := range []struct {
		name, revision, selector, value string
	}{
		{"original pool", "", appsv1.ControllerRevisionHashLabelKey, "previous-template"},
		{"retained pool", "retained", constants.LabelOpenBaoRevision, "retained"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newMinimalCluster("svc-rolling", "default")
			cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
			cluster.Spec.TLS.Mode = openbaov1alpha1.TLSModeACME
			cluster.Spec.TLS.ACME = &openbaov1alpha1.ACMEConfig{}
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{
				Revision: tt.revision, ControllerRevision: "previous-template",
			})
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster).WithReturnManagedFields().Build()
			m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
			for _, name := range []string{externalServiceName(cluster), resourceidentity.ACMEServiceName(cluster)} {
				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, UID: types.UID(name)},
					Spec:       corev1.ServiceSpec{Selector: resourceidentity.ServicePodSelector(cluster)},
				}
				service.Spec.Selector[tt.selector] = tt.value
				require.NoError(t, resourceapply.PrepareOwned(service, cluster, testScheme))
				require.NoError(t, c.Create(ctx, service, client.FieldOwner(constants.FieldOwnerOpenBaoOperator)))
			}

			require.NoError(t, m.ensureExternalService(ctx, logr.Discard(), cluster))
			require.NoError(t, m.ensureACMEChallengeService(ctx, logr.Discard(), cluster))
			want := resourceidentity.Labels(cluster)
			want[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
			for _, name := range []string{externalServiceName(cluster), resourceidentity.ACMEServiceName(cluster)} {
				service := &corev1.Service{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, service))
				require.Equal(t, types.UID(name), service.UID)
				require.True(t, metav1.IsControlledBy(service, cluster))
				require.Equal(t, string(cluster.UID), service.Annotations[constants.AnnotationOpenBaoOwnerUID])
				require.Equal(t, want, service.Spec.Selector, name)
			}
		})
	}
}

func TestEnsureReadReplicaService_CreatesDedicatedSelector(t *testing.T) {
	cluster := newMinimalCluster("svc-read", "default")
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{
		Replicas: 2,
		Service: &openbaov1alpha1.ReadReplicaServiceConfig{
			Enabled: true,
			Annotations: map[string]string{
				"example.com/expose": labelValueTrue,
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.ensureReadReplicaService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureReadReplicaService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.ReadReplicaServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get read Service: %v", err)
	}

	if got := service.Spec.Selector[constants.LabelOpenBaoWorkloadPool]; got != constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		t.Fatalf("selector workload pool = %q, want %q", got, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
	}
	if got := service.Annotations["example.com/expose"]; got != labelValueTrue {
		t.Fatalf("annotation = %q, want %q", got, labelValueTrue)
	}
}

func TestEnsureMetricsService_CreatesActiveMetricsSelector(t *testing.T) {
	cluster := newMinimalCluster("svc-metrics", "default")
	cluster.Spec.Observability = &openbaov1alpha1.ObservabilityConfig{
		Metrics: &openbaov1alpha1.MetricsConfig{Enabled: true},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.ensureMetricsService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureMetricsService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      metricsServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get metrics Service: %v", err)
	}

	if got := service.Spec.Selector[portopenbao.LabelActive]; got != labelValueTrue {
		t.Fatalf("selector %s = %q, want true", portopenbao.LabelActive, got)
	}
	if _, ok := service.Spec.Selector[constants.LabelOpenBaoWorkloadPool]; ok {
		t.Fatalf("did not expect metrics Service selector to pin a workload pool")
	}
	if got := service.Labels[metricsScrapeProfileLabel]; got != metricsScrapeProfileActive {
		t.Fatalf("scrape profile label = %q, want %q", got, metricsScrapeProfileActive)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Name != metricsServicePortName {
		t.Fatalf("unexpected metrics Service ports: %#v", service.Spec.Ports)
	}
}

func TestEnsureMetricsService_AllNodesUsesHeadlessMetricsListener(t *testing.T) {
	cluster := newMinimalCluster("svc-all-nodes", "default")
	cluster.Spec.Observability = &openbaov1alpha1.ObservabilityConfig{
		Metrics: &openbaov1alpha1.MetricsConfig{
			Enabled:       true,
			ScrapeProfile: metricsScrapeProfileAllNode,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.ensureMetricsService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureMetricsService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      metricsServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get metrics Service: %v", err)
	}

	if _, ok := service.Spec.Selector[portopenbao.LabelActive]; ok {
		t.Fatalf("did not expect all-node metrics Service selector to require active pod")
	}
	if service.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Fatalf("clusterIP = %q, want headless", service.Spec.ClusterIP)
	}
	if !service.Spec.PublishNotReadyAddresses {
		t.Fatalf("expected all-node metrics Service to publish not-ready addresses")
	}
	if got := service.Labels[metricsScrapeProfileLabel]; got != metricsScrapeProfileAllNode {
		t.Fatalf("scrape profile label = %q, want %q", got, metricsScrapeProfileAllNode)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != constants.PortMetrics {
		t.Fatalf("unexpected metrics Service ports: %#v", service.Spec.Ports)
	}
}

func TestEnsureHeadlessService_RemainsBroadAcrossPools(t *testing.T) {
	cluster := newMinimalCluster("svc-headless", "default")
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}

	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.ensureHeadlessService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureHeadlessService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.HeadlessServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get headless Service: %v", err)
	}

	if _, ok := service.Spec.Selector[constants.LabelOpenBaoWorkloadPool]; ok {
		t.Fatalf("did not expect headless Service selector to pin a workload pool")
	}
}

func TestDeleteServiceIfExistsRejectsUnownedService(t *testing.T) {
	cluster := newMinimalCluster("svc-delete", "default")
	cluster.UID = types.UID("svc-delete-uid")
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      externalServiceName(cluster),
			Namespace: cluster.Namespace,
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster, service).
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	err := manager.deleteServiceIfExists(context.Background(), cluster, service.Name)
	if err == nil {
		t.Fatal("deleteServiceIfExists() error = nil, want owner proof error")
	}

	current := &corev1.Service{}
	if getErr := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(service), current); getErr != nil {
		t.Fatalf("expected unowned Service to remain: %v", getErr)
	}
}

func TestDeleteServiceIfExistsDeletesOwnedService(t *testing.T) {
	cluster := newMinimalCluster("svc-delete-owned", "default")
	cluster.UID = types.UID("svc-delete-owned-uid")
	controller := true
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      externalServiceName(cluster),
			Namespace: cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: openbaov1alpha1.GroupVersion.String(),
				Kind:       "OpenBaoCluster",
				Name:       cluster.Name,
				UID:        cluster.UID,
				Controller: &controller,
			}},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster, service).
		Build()
	manager := NewManager(k8sClient, testScheme, "operators", constants.PlatformKubernetes)

	if err := manager.deleteServiceIfExists(context.Background(), cluster, service.Name); err != nil {
		t.Fatalf("deleteServiceIfExists() error = %v", err)
	}

	current := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(service), current); err == nil {
		t.Fatal("expected owned Service to be deleted")
	}
}
