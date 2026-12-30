package networking

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func serviceFixture(cluster *openbaov1alpha1.OpenBaoCluster) (*Manager, client.Client) {
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster).WithReturnManagedFields().Build()
	return NewManager(c, testScheme, "operators", constants.PlatformKubernetes), c
}

func TestEnsureExternalService_UsesSharedClientSelector(t *testing.T) {
	cluster := newMinimalCluster("svc-test", "default")
	cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 2}

	manager, k8sClient := serviceFixture(cluster)

	if err := manager.ensureExternalService(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("ensureExternalService() error = %v", err)
	}

	service := &corev1.Service{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.PublicServiceName(cluster),
	}, service); err != nil {
		t.Fatalf("failed to get external Service: %v", err)
	}

	if _, ok := service.Spec.Selector[constants.LabelOpenBaoWorkloadPool]; ok {
		t.Fatalf("did not expect external Service selector to pin a workload pool")
	}
}

func ownedService(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, name string) *corev1.Service {
	t.Helper()
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: cluster.Namespace, UID: types.UID(name + "-uid"), ResourceVersion: "17",
	}}
	require.NoError(t, resourceapply.PrepareOwned(service, cluster, testScheme))
	return service
}

func TestEnsureExternalServiceStopsAndRecoversInOrder(t *testing.T) {
	const stable, blue, green = "edge-public", "edge-public-blue", "edge-public-green"
	for _, mode := range []struct {
		name, first string
		required    bool
	}{
		{"disabled", "delete " + stable, false},
		{"required", "apply " + stable, true},
	} {
		steps := []string{mode.first, "delete " + blue, "delete " + green}
		for i, failed := range steps {
			t.Run(mode.name+"/"+failed, func(t *testing.T) {
				cluster := newMinimalCluster("edge", "default")
				if mode.required {
					cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
				}
				failure := errors.New("injected " + failed + " failure")
				failOn := failed
				var attempts []string
				record := func(action string) error {
					attempts = append(attempts, action)
					if action == failOn {
						return failure
					}
					return nil
				}
				c := fake.NewClientBuilder().WithScheme(testScheme).WithReturnManagedFields().WithObjects(
					ownedService(t, cluster, stable), ownedService(t, cluster, blue), ownedService(t, cluster, green),
				).WithInterceptorFuncs(interceptor.Funcs{
					Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
						opts ...client.ApplyOption) error {
						if err := record("apply " + obj.(metav1.Object).GetName()); err != nil {
							return err
						}
						return c.Apply(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if err := record("delete " + obj.GetName()); err != nil {
							return err
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
				m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
				require.ErrorIs(t, m.ensureExternalService(t.Context(), logr.Discard(), cluster), failure)
				require.Equal(t, steps[:i+1], attempts)

				// Retry from the partially reconciled state. An existing backend is applied again.
				failOn, attempts = "", nil
				require.NoError(t, m.ensureExternalService(t.Context(), logr.Discard(), cluster))
				retry := steps[i:]
				if mode.required && i > 0 {
					retry = append([]string{mode.first}, retry...)
				}
				require.Equal(t, retry, attempts)
				var services corev1.ServiceList
				require.NoError(t, c.List(t.Context(), &services))
				if mode.required {
					require.Len(t, services.Items, 1)
					require.Equal(t, stable, services.Items[0].Name)
					selector := services.Items[0].Spec.Selector
					require.Equal(t, "edge", selector[constants.LabelOpenBaoCluster])
					require.Equal(t, constants.ComponentOpenBaoCluster, selector[constants.LabelOpenBaoComponent])
					require.NotContains(t, selector, constants.LabelOpenBaoRevision)
					require.NotContains(t, selector, constants.LabelOpenBaoWorkloadPool)
				} else {
					require.Empty(t, services.Items)
				}
			})
		}
	}
}

func TestEnsureExternalServiceForRouteOnly(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		ingress, tls, restored bool
	}{
		{name: "Ingress", ingress: true},
		{name: "Gateway HTTPRoute"},
		{name: "Gateway TLSRoute", tls: true},
		{name: "restored with Ingress", ingress: true, restored: true},
		{name: "restored with Gateway", restored: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("edge", "default")
			if tt.restored {
				cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "restore"}
			}
			if tt.ingress {
				cluster.Spec.Ingress = &openbaov1alpha1.IngressConfig{Enabled: true, Host: "bao.example.test"}
			} else {
				cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
					Enabled: true, Hostname: "bao.example.test", TLSPassthrough: tt.tls,
					GatewayRef: openbaov1alpha1.GatewayReference{Name: "edge"},
				}
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithReturnManagedFields().WithObjects(
				ownedService(t, cluster, "edge-public-blue"), ownedService(t, cluster, "edge-public-green"),
			).Build()
			m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
			require.NoError(t, m.ensureExternalService(t.Context(), logr.Discard(), cluster))
			var services corev1.ServiceList
			require.NoError(t, c.List(t.Context(), &services))
			if tt.restored {
				require.Empty(t, services.Items)
				return
			}
			require.Len(t, services.Items, 1)
			require.Equal(t, "edge-public", services.Items[0].Name)
			require.Equal(t, corev1.ServiceTypeClusterIP, services.Items[0].Spec.Type)
		})
	}
}

func TestRestoreOriginOnlyReconcilesRequestedExternalService(t *testing.T) {
	for _, tt := range []struct {
		name    string
		service *openbaov1alpha1.ServiceConfig
	}{
		{"Ingress alone", nil},
		{"requested Service", &openbaov1alpha1.ServiceConfig{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("edge", "default")
			cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "restore"}
			cluster.Spec.Ingress = &openbaov1alpha1.IngressConfig{Enabled: true, Host: "bao.example.test"}
			cluster.Spec.Service = tt.service
			legacy := ownedService(t, cluster, "edge-public-blue")
			c := fake.NewClientBuilder().WithScheme(testScheme).WithReturnManagedFields().WithObjects(legacy).Build()
			m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
			require.NoError(t, m.Reconcile(t.Context(), logr.Discard(), cluster))
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: "edge-public"}
			stableErr := c.Get(t.Context(), key, &corev1.Service{})
			legacyErr := c.Get(t.Context(), client.ObjectKeyFromObject(legacy), &corev1.Service{})
			if tt.service == nil {
				require.True(t, apierrors.IsNotFound(stableErr))
				require.NoError(t, legacyErr)
			} else {
				require.NoError(t, stableErr)
				require.True(t, apierrors.IsNotFound(legacyErr))
			}
		})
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
			m, c := serviceFixture(cluster)
			for _, name := range []string{resourceidentity.PublicServiceName(cluster), resourceidentity.ACMEServiceName(cluster)} {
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
			for _, name := range []string{resourceidentity.PublicServiceName(cluster), resourceidentity.ACMEServiceName(cluster)} {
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

	manager, k8sClient := serviceFixture(cluster)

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

	manager, k8sClient := serviceFixture(cluster)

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

	manager, k8sClient := serviceFixture(cluster)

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

	manager, k8sClient := serviceFixture(cluster)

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
			Name:      resourceidentity.PublicServiceName(cluster),
			Namespace: cluster.Namespace,
			UID:       "unowned-service",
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
			Name:      resourceidentity.PublicServiceName(cluster),
			Namespace: cluster.Namespace,
			UID:       "owned-service",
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

func TestDeleteServiceIfExistsRejectsStaleOwnership(t *testing.T) {
	cluster := newMinimalCluster("edge", "default")
	cached := ownedService(t, cluster, "edge-public")
	foreign := cached.DeepCopy()
	foreign.ResourceVersion = "18"
	foreign.OwnerReferences[0].UID = foreignOwnerUID
	foreign.Annotations[constants.AnnotationOpenBaoOwnerUID] = foreignOwnerUID
	live := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(foreign).Build()
	deletes := 0
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cached).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			deletes++
			return errors.New("unexpected delete")
		},
	}).Build()
	m := NewManagerWithReader(c, live, testScheme, "operators", constants.PlatformKubernetes)
	err := m.deleteServiceIfExists(t.Context(), cluster, cached.Name)
	require.Zero(t, deletes)
	require.ErrorContains(t, err, "owner proof")
}

func TestDeleteServiceIfExistsRejectsIncompleteIdentity(t *testing.T) {
	for _, tt := range []struct {
		name string
		omit func(client.Object)
	}{
		{"missing UID", func(o client.Object) { o.SetUID("") }},
		{"missing resourceVersion", func(o client.Object) { o.SetResourceVersion("") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("edge", "default")
			service := ownedService(t, cluster, "edge-public")
			deletes := 0
			c := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object,
					_ ...client.GetOption) error {
					require.Equal(t, client.ObjectKeyFromObject(service), key)
					service.DeepCopyInto(obj.(*corev1.Service))
					tt.omit(obj)
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					deletes++
					return errors.New("unexpected delete")
				},
			}).Build()
			m := NewManager(c, testScheme, "operators", constants.PlatformKubernetes)
			err := m.deleteServiceIfExists(t.Context(), cluster, service.Name)
			require.Zero(t, deletes)
			require.Error(t, err)
		})
	}
}

func TestDeleteServiceIfExistsPinsObservedIdentity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		changeOwner bool
	}{
		{"matching annotation alone", false},
		{"same UID changes owner after read", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("edge", "default")
			observed := ownedService(t, cluster, "edge-public")
			observed.OwnerReferences = nil
			key := client.ObjectKeyFromObject(observed)
			live := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(observed.DeepCopy()).Build()
			reads, deletes := 0, 0
			reader := interceptor.NewClient(live, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object,
					opts ...client.GetOption) error {
					reads++
					return c.Get(ctx, k, obj, opts...)
				},
			})
			cached := observed.DeepCopy()
			cached.ResourceVersion = "16"
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cached).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					require.Equal(t, key, client.ObjectKeyFromObject(obj))
					if tt.changeOwner && deletes == 1 {
						changed := observed.DeepCopy()
						changed.Annotations[constants.AnnotationOpenBaoOwnerUID] = foreignOwnerUID
						require.NoError(t, live.Update(ctx, changed))
						require.Equal(t, observed.UID, changed.UID)
						require.NotEqual(t, observed.ResourceVersion, changed.ResourceVersion)
					}
					// The fake checks resourceVersion only. Check both options against the original read.
					pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					require.NotNil(t, pre)
					require.Equal(t, observed.UID, ptr.Deref(pre.UID, ""), "UID precondition")
					require.Equal(t, observed.ResourceVersion, ptr.Deref(pre.ResourceVersion, ""), "resourceVersion precondition")
					return live.Delete(ctx, obj, opts...)
				},
			}).Build()
			m := NewManagerWithReader(c, reader, testScheme, "operators", constants.PlatformKubernetes)
			err := m.deleteServiceIfExists(t.Context(), cluster, observed.Name)
			require.Equal(t, 1, reads)
			require.Equal(t, 1, deletes)
			current := &corev1.Service{}
			if !tt.changeOwner {
				require.NoError(t, err)
				require.True(t, apierrors.IsNotFound(live.Get(t.Context(), key, current)))
				return
			}
			require.True(t, apierrors.IsConflict(err), "delete error = %v", err)
			err = m.deleteServiceIfExists(t.Context(), cluster, observed.Name)
			require.Equal(t, 2, reads)
			require.Equal(t, 1, deletes)
			require.ErrorContains(t, err, "owner proof")
			require.NoError(t, live.Get(t.Context(), key, current))
			require.Equal(t, observed.UID, current.UID)
			require.Equal(t, foreignOwnerUID, current.Annotations[constants.AnnotationOpenBaoOwnerUID])
		})
	}
}
