//go:build integration
// +build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	networkingmanager "github.com/kubebao/openbao-operator/internal/service/networking"
)

func TestInfraNetwork_ClientServicePrimaryFamilyChange(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	for _, pool := range []string{"main", "read"} {
		t.Run(pool, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, "primary-family-"+pool)
			key := client.ObjectKey{Namespace: namespace, Name: cluster.Name + infraPublicServiceSuffix}
			if pool == "main" {
				cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
			} else {
				cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1,
					Service: &openbaov1alpha1.ReadReplicaServiceConfig{Enabled: true}}
				key.Name = resourceidentity.ReadReplicaServiceName(cluster)
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			manager := networkingmanager.NewManager(newControllerClient(t), k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)
			require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
			service := &corev1.Service{}
			require.NoError(t, k8sClient.Get(ctx, key, service))
			uid, clusterIPs, families := service.UID, service.Spec.ClusterIPs, service.Spec.IPFamilies
			require.NotEmpty(t, families)
			requested := corev1.IPv6Protocol
			if families[0] == corev1.IPv6Protocol {
				requested = corev1.IPv4Protocol
			}
			configure := func(families ...corev1.IPFamily) {
				if pool == "main" {
					cluster.Spec.Service.IPFamilies = families
				} else {
					cluster.Spec.ReadReplicas.Service.IPFamilies = families
				}
			}
			configure(requested)
			// Admission cannot infer a Service's allocated family from an older
			// CR that omitted ipFamilies. The runtime check must inspect the Service.
			require.NoError(t, k8sClient.Update(ctx, cluster))
			err := manager.Reconcile(ctx, logr.Discard(), cluster)
			require.ErrorIs(t, err, networkingmanager.ErrServiceIPFamilyChangeNotSupported)
			require.ErrorContains(t, err, "keep "+string(families[0])+" first")
			require.NoError(t, k8sClient.Get(ctx, key, service))
			require.Equal(t, uid, service.UID)
			require.Equal(t, clusterIPs, service.Spec.ClusterIPs)
			require.Equal(t, families, service.Spec.IPFamilies)
			configure(families[0])
			require.NoError(t, k8sClient.Update(ctx, cluster))
			require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
			configure(requested)
			require.NoError(t, k8sClient.Update(ctx, cluster))
			require.ErrorIs(t, manager.Reconcile(ctx, logr.Discard(), cluster), networkingmanager.ErrServiceIPFamilyChangeNotSupported)
			configure()
			require.NoError(t, k8sClient.Update(ctx, cluster))
			require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
			require.NoError(t, k8sClient.Get(ctx, key, service))
			require.Equal(t, uid, service.UID)
			require.Equal(t, clusterIPs, service.Spec.ClusterIPs)
			require.Equal(t, families, service.Spec.IPFamilies)
		})
	}
}

func TestInfraNetwork_HeadlessServicePreservesPrimaryFamilyWhileUpgradingPolicy(t *testing.T) {
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "headless-family")
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, namespace, cluster.Name)
	c := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	require.NoError(t, reconcileClusterResources(ctx, logr.Discard(), c, k8sScheme, cluster, spec))
	service := &corev1.Service{}
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, c.Get(ctx, key, service))
	uid, clusterIPs, families := service.UID, service.Spec.ClusterIPs, service.Spec.IPFamilies
	// Simulate a Service created by the previous single-stack default. Repair
	// its policy through SSA without replacing its identity or primary family.
	service.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
	require.NoError(t, c.Update(ctx, service))
	for range 2 {
		require.NoError(t, reconcileClusterResources(ctx, logr.Discard(), c, k8sScheme, cluster, spec))
	}
	require.NoError(t, c.Get(ctx, key, service))
	require.Equal(t, uid, service.UID)
	require.Equal(t, clusterIPs, service.Spec.ClusterIPs)
	require.Equal(t, families, service.Spec.IPFamilies)
	require.Equal(t, corev1.IPFamilyPolicyPreferDualStack, *service.Spec.IPFamilyPolicy)
}

const (
	infraPublicServiceSuffix    = "-public"
	infraHTTPRouteSuffix        = "-httproute"
	infraTLSRouteSuffix         = "-tlsroute"
	infraBackendTLSPolicySuffix = "-backend-tls-policy"
	gatewayCAConfigMapKeyCACert = "ca.crt"
)

func TestInfraNetwork_ServiceSelectorsExcludeHelperPods(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "infra-server-backends")
	cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, namespace, cluster.Name)
	c := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	require.NoError(t, reconcileClusterResources(ctx, logr.Discard(), c, k8sScheme, cluster, spec))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts))
	require.NotContains(t, sts.Spec.Selector.MatchLabels, constants.LabelOpenBaoComponent,
		"the immutable StatefulSet selector must remain compatible with existing workloads")
	for name, podLabels := range map[string]map[string]string{
		"server": sts.Spec.Template.Labels,
		"helper": resourceidentity.Labels(cluster),
	} {
		if name == "helper" {
			podLabels[constants.LabelOpenBaoComponent] = "upgrade"
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: podLabels},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test", Image: "test.invalid/fixture:latest"}}}}
		require.NoError(t, c.Create(ctx, pod))
	}
	for _, name := range []string{cluster.Name, cluster.Name + infraPublicServiceSuffix} {
		svc := &corev1.Service{}
		key := client.ObjectKey{Namespace: namespace, Name: name}
		require.NoError(t, k8sClient.Get(ctx, key, svc))
		uid, clusterIP := svc.UID, svc.Spec.ClusterIP
		// Simulate an existing broad selector, then repair it through real SSA.
		delete(svc.Spec.Selector, constants.LabelOpenBaoComponent)
		require.NoError(t, c.Update(ctx, svc))
		before := &corev1.PodList{}
		require.NoError(t, k8sClient.List(ctx, before,
			client.InNamespace(namespace), client.MatchingLabels(svc.Spec.Selector)))
		require.Len(t, before.Items, 2)
		require.NoError(t, reconcileClusterResources(ctx, logr.Discard(), c, k8sScheme, cluster, spec))
		require.NoError(t, k8sClient.Get(ctx, key, svc))
		require.Equal(t, uid, svc.UID)
		require.Equal(t, clusterIP, svc.Spec.ClusterIP)
		after := &corev1.PodList{}
		require.NoError(t, k8sClient.List(ctx, after,
			client.InNamespace(namespace), client.MatchingLabels(svc.Spec.Selector)))
		require.Len(t, after.Items, 1)
		require.Equal(t, "server", after.Items[0].Name)
	}
}

func TestInfraNetwork_HeadlessService_IsIdempotent(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-headless")
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)

	controllerClient := newControllerClient(t)

	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() second call error = %v", err)
	}

	headless := &corev1.Service{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, headless); err != nil {
		t.Fatalf("expected headless Service to exist: %v", err)
	}
	if headless.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Fatalf("expected headless Service ClusterIP None, got %q", headless.Spec.ClusterIP)
	}
	if !headless.Spec.PublishNotReadyAddresses {
		t.Fatalf("expected headless Service publishNotReadyAddresses to be true")
	}
	if len(headless.Spec.Ports) == 0 || headless.Spec.Ports[0].Port != constants.PortAPI {
		t.Fatalf("expected headless Service port %d, got %#v", constants.PortAPI, headless.Spec.Ports)
	}
}

func TestInfraNetwork_ExternalService_CreatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-external")
	cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{
		Type: corev1.ServiceTypeLoadBalancer,
		Annotations: map[string]string{
			"service-annotation": testTrueString,
		},
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	externalName := cluster.Name + infraPublicServiceSuffix
	external := &corev1.Service{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: externalName}, external); err != nil {
		t.Fatalf("expected external Service to exist: %v", err)
	}
	if external.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Fatalf("expected ServiceType LoadBalancer, got %q", external.Spec.Type)
	}
	if external.Annotations["service-annotation"] != testTrueString {
		t.Fatalf("expected annotation service-annotation=true, got %#v", external.Annotations)
	}

	// Remove all configs that require an external Service and reconcile again; it should delete.
	cluster.Spec.Service = nil
	cluster.Spec.Ingress = nil
	cluster.Spec.Gateway = nil
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling external access error = %v", err)
	}

	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: externalName}, external); err == nil {
		t.Fatalf("expected external Service to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get external Service: %v", err)
	}
}

func TestInfraNetwork_ActiveMetricsListenerChangesPort(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	cluster := newMinimalClusterObj(newTestNamespace(t), "observed")
	cluster.Spec.Version, cluster.Spec.Image = testOpenBaoVersion250, testOpenBaoImage250
	cluster.Spec.Observability = &openbaov1alpha1.ObservabilityConfig{
		Metrics: &openbaov1alpha1.MetricsConfig{Enabled: true, ScrapeProfile: "Active"},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	manager := networkingmanager.NewManager(newControllerClient(t), k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: "observed-metrics"}
	monitor := &unstructured.Unstructured{}
	monitor.SetAPIVersion("monitoring.coreos.com/v1")
	monitor.SetKind("ServiceMonitor")
	require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
	var first *corev1.Service
	var monitorUID types.UID
	checkScrape := func(port int32, target string) {
		t.Helper()
		svc := &corev1.Service{}
		require.NoError(t, k8sClient.Get(ctx, key, svc))
		require.Equal(t, "true", svc.Spec.Selector["openbao-active"])
		require.False(t, svc.Spec.PublishNotReadyAddresses)
		// A stale entry can survive a port change in a server-side apply list.
		require.Equal(t, []corev1.ServicePort{{
			Name: "https-metrics", Protocol: corev1.ProtocolTCP, Port: port, TargetPort: intstr.FromString(target),
		}}, svc.Spec.Ports)
		require.NoError(t, k8sClient.Get(ctx, key, monitor))
		endpoints, found, err := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, endpoints, 1)
		endpoint, ok := endpoints[0].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "https-metrics", endpoint["port"])

		if first == nil {
			first, monitorUID = svc, monitor.GetUID()
			require.NotEmpty(t, first.UID)
			require.NotEmpty(t, first.Spec.ClusterIPs)
			require.NotContains(t, first.Spec.ClusterIPs, "None")
			require.NotEmpty(t, monitorUID)
			return
		}
		require.Equal(t, first.UID, svc.UID)
		require.Equal(t, first.Spec.ClusterIPs, svc.Spec.ClusterIPs)
		require.Equal(t, first.Spec.Selector, svc.Spec.Selector)
		require.Equal(t, monitorUID, monitor.GetUID())
	}
	configure := func(listener, scrape bool) {
		t.Helper()
		current := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), current))
		require.Equal(t, cluster.UID, current.UID)
		current.Spec.Observability.Metrics.MetricsOnlyListener = &openbaov1alpha1.MetricsOnlyListenerConfig{
			Enabled: ptr.To(listener), Port: 9202,
		}
		current.Spec.Observability.Metrics.ServiceMonitor = &openbaov1alpha1.ServiceMonitorConfig{Enabled: scrape}
		require.NoError(t, k8sClient.Update(ctx, current))
		require.NoError(t, manager.Reconcile(ctx, logr.Discard(), current))
	}

	checkScrape(8200, "api")
	configure(true, true)
	checkScrape(9202, "metrics")
	configure(false, true)
	checkScrape(8200, "api")
	configure(true, true)
	checkScrape(9202, "metrics")

	// Disable only the monitor. The dedicated listener is still requested.
	configure(true, false)
	for _, obj := range []client.Object{&corev1.Service{}, monitor} {
		err := k8sClient.Get(ctx, key, obj)
		require.True(t, apierrors.IsNotFound(err), "get %T: %v", obj, err)
		var status *apierrors.StatusError
		require.ErrorAs(t, err, &status)
		require.NotNil(t, status.ErrStatus.Details)
		require.Equal(t, key.Name, status.ErrStatus.Details.Name)
	}
}

func TestInfraNetwork_Ingress_CreatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-ingress")
	cluster.Spec.Ingress = &openbaov1alpha1.IngressConfig{
		Enabled: true,
		Host:    "bao.example.local",
	}
	cluster.Spec.Network = &openbaov1alpha1.NetworkConfig{
		TrustedIngressPeers: []networkingv1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": "ingress-system",
					},
				},
			},
		},
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	ing := &networkingv1.Ingress{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, ing); err != nil {
		t.Fatalf("expected Ingress to exist: %v", err)
	}
	require.Equal(t, []networkingv1.IngressTLS{{
		Hosts: []string{"bao.example.local"}, SecretName: resourceidentity.TLSServerSecretName(cluster),
	}}, ing.Spec.TLS)
	require.Len(t, ing.Spec.Rules, 1)
	require.Equal(t, "bao.example.local", ing.Spec.Rules[0].Host)
	require.NotNil(t, ing.Spec.Rules[0].HTTP)
	require.Len(t, ing.Spec.Rules[0].HTTP.Paths, 1)
	backend := ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service
	require.NotNil(t, backend)
	require.Equal(t, cluster.Name+"-public", backend.Name)
	serviceKey := types.NamespacedName{Namespace: namespace, Name: backend.Name}
	require.NoError(t, k8sClient.Get(ctx, serviceKey, &corev1.Service{}), "the Ingress needs a Service behind it")

	// Disable ingress and ensure deletion.
	cluster.Spec.Ingress.Enabled = false
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling ingress error = %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, ing); err == nil {
		t.Fatalf("expected Ingress to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get ingress: %v", err)
	}
}

func TestInfraNetwork_HTTPRoute_CreatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-gateway")
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true,
		GatewayRef: openbaov1alpha1.GatewayReference{
			Name: "traefik-gateway",
		},
		Hostname: "bao.example.local",
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	httpRoute := &gatewayv1.HTTPRoute{}
	routeName := cluster.Name + infraHTTPRouteSuffix
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: routeName}, httpRoute); err != nil {
		t.Fatalf("expected HTTPRoute to exist: %v", err)
	}
	if len(httpRoute.Spec.Hostnames) != 1 || string(httpRoute.Spec.Hostnames[0]) != "bao.example.local" {
		t.Fatalf("expected HTTPRoute hostname %q, got %#v", "bao.example.local", httpRoute.Spec.Hostnames)
	}
	if len(httpRoute.Spec.ParentRefs) != 1 || string(httpRoute.Spec.ParentRefs[0].Name) != "traefik-gateway" {
		t.Fatalf("expected HTTPRoute parent ref %q, got %#v", "traefik-gateway", httpRoute.Spec.ParentRefs)
	}

	// Disable Gateway and reconcile again; HTTPRoute should be deleted.
	cluster.Spec.Gateway.Enabled = false
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling gateway error = %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: routeName}, httpRoute); err == nil {
		t.Fatalf("expected HTTPRoute to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get HTTPRoute: %v", err)
	}
}

// Clients keep one route and one Service while the voters change version.
func TestInfraNetwork_GatewayRoutingDuringRollingUpgrade(t *testing.T) {
	for _, tt := range []struct {
		name, suffix string
		passthrough  bool
	}{
		{name: "HTTPRoute", suffix: infraHTTPRouteSuffix},
		{name: "TLSRoute", suffix: infraTLSRouteSuffix, passthrough: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, "infra-gateway-upgrade")
			cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
				Enabled: true, TLSPassthrough: tt.passthrough, Hostname: "bao.example.local",
				GatewayRef: openbaov1alpha1.GatewayReference{Name: "traefik-gateway"},
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			createTLSSecret(t, namespace, cluster.Name)
			from, target := cluster.Spec.Version, "2.7.4"
			manager := networkingmanager.NewManager(newControllerClient(t), k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)

			type routing struct {
				routeUID, serviceUID               types.UID
				routeGeneration, serviceGeneration int64
				routeSpec                          any
				serviceSpec                        corev1.ServiceSpec
			}
			reconcile := func(change func(*openbaov1alpha1.OpenBaoClusterStatus)) routing {
				t.Helper()
				updateClusterStatus(t, cluster, change)
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
				service := &corev1.Service{}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cluster.Name + infraPublicServiceSuffix}, service))
				seen := routing{serviceUID: service.UID, serviceGeneration: service.Generation, serviceSpec: service.Spec}
				key := client.ObjectKey{Namespace: namespace, Name: cluster.Name + tt.suffix}
				if tt.passthrough {
					route := &gatewayv1.TLSRoute{}
					require.NoError(t, k8sClient.Get(ctx, key, route))
					seen.routeUID, seen.routeGeneration, seen.routeSpec = route.UID, route.Generation, route.Spec
				} else {
					route := &gatewayv1.HTTPRoute{}
					require.NoError(t, k8sClient.Get(ctx, key, route))
					seen.routeUID, seen.routeGeneration, seen.routeSpec = route.UID, route.Generation, route.Spec
				}
				return seen
			}

			before := reconcile(func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.Initialized, status.CurrentVersion = true, from
				status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			})
			cluster.Spec.Version, cluster.Spec.Image = target, "openbao/openbao:"+target
			require.NoError(t, k8sClient.Update(ctx, cluster))
			require.Equal(t, before, reconcile(func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.Upgrade = &openbaov1alpha1.UpgradeProgress{
					ExecutionID: "upgrade", FromVersion: from, TargetVersion: target, CurrentPartition: 1, CompletedPods: []int32{2},
				}
			}), "during the upgrade")
			require.Equal(t, before, reconcile(func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.CurrentVersion, status.Upgrade = target, nil
			}), "after the upgrade")
		})
	}
}

func TestInfraNetwork_GatewayCAConfigMap_CreatesUpdatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-gateway-ca")
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true,
		GatewayRef: openbaov1alpha1.GatewayReference{
			Name: "traefik-gateway",
		},
		Hostname: "bao.example.local",
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)

	ca1 := []byte("ca-1")
	createCASecret(t, namespace, cluster.Name, ca1)

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	cm := &corev1.ConfigMap{}
	cmName := cluster.Name + constants.SuffixTLSCA
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cmName}, cm); err != nil {
		t.Fatalf("expected Gateway CA ConfigMap to exist: %v", err)
	}
	if cm.Data[gatewayCAConfigMapKeyCACert] != string(ca1) {
		t.Fatalf("expected ConfigMap ca.crt=%q got %q", string(ca1), cm.Data[gatewayCAConfigMapKeyCACert])
	}

	// Update CA Secret, reconcile, and expect ConfigMap to update.
	secret := &corev1.Secret{}
	secretName := cluster.Name + constants.SuffixTLSCA
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, secret); err != nil {
		t.Fatalf("get CA secret: %v", err)
	}
	ca2 := []byte("ca-2")
	secret.Data = map[string][]byte{"ca.crt": ca2}
	if err := k8sClient.Update(ctx, secret); err != nil {
		t.Fatalf("update CA secret: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after CA update error = %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cmName}, cm); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	if cm.Data[gatewayCAConfigMapKeyCACert] != string(ca2) {
		t.Fatalf("expected ConfigMap ca.crt=%q got %q", string(ca2), cm.Data[gatewayCAConfigMapKeyCACert])
	}

	// Disable Gateway and reconcile again; ConfigMap should be deleted.
	cluster.Spec.Gateway.Enabled = false
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, logr.Discard(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling gateway error = %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cmName}, cm); err == nil {
		t.Fatalf("expected Gateway CA ConfigMap to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get ConfigMap: %v", err)
	}
}

func createLegacyService(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, suffix string) *corev1.Service {
	t.Helper()
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name + suffix,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{integrationOwnerRef(cluster)},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "api", Port: constants.PortAPI, Protocol: corev1.ProtocolTCP}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, service))
	return service
}

func TestInfraNetwork_LegacyServiceDeleteConflictsAfterUpdate(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	cluster := newMinimalClusterObj(newTestNamespace(t), "legacy-race")
	cluster.Spec.Service = &openbaov1alpha1.ServiceConfig{}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	blue := createLegacyService(t, cluster, "-public-blue")
	green := createLegacyService(t, cluster, "-public-green")

	var deletes []string
	var firstDeleteErr error
	controller := interceptor.NewClient(newControllerClient(t), interceptor.Funcs{
		Delete: func(call context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes = append(deletes, obj.GetName())
			if obj.GetName() == blue.Name && len(deletes) == 1 {
				// Keep the UID and owner so only a version precondition can reject the delete.
				changed := blue.DeepCopy()
				changed.Annotations = map[string]string{"example.com/change": "concurrent"}
				require.NoError(t, k8sClient.Update(call, changed))
				require.Equal(t, blue.UID, changed.UID)
				require.NotEqual(t, blue.ResourceVersion, changed.ResourceVersion)
				firstDeleteErr = c.Delete(call, obj, opts...)
				return firstDeleteErr
			}
			return c.Delete(call, obj, opts...)
		},
	})
	manager := networkingmanager.NewManager(controller, k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)
	err := manager.Reconcile(ctx, logr.Discard(), cluster)
	require.True(t, apierrors.IsConflict(err), "stale Service delete must conflict: %v", err)
	require.Equal(t, []string{blue.Name}, deletes)
	require.True(t, apierrors.IsConflict(firstDeleteErr), "DELETE response: %v", firstDeleteErr)
	current := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(blue), current))
	require.Equal(t, blue.UID, current.UID)
	require.Nil(t, current.DeletionTimestamp)
	require.Equal(t, "concurrent", current.Annotations["example.com/change"])
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(green), current))
	require.Equal(t, green.UID, current.UID)
	require.Equal(t, green.ResourceVersion, current.ResourceVersion)
	require.Nil(t, current.DeletionTimestamp)
	stable := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name + infraPublicServiceSuffix}
	require.NoError(t, k8sClient.Get(ctx, stable, current))
	require.Nil(t, current.DeletionTimestamp)
	stableUID := current.UID

	require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
	require.Equal(t, []string{blue.Name, blue.Name, green.Name}, deletes)
	require.NoError(t, k8sClient.Get(ctx, stable, current))
	require.Equal(t, stableUID, current.UID)
	for _, service := range []*corev1.Service{blue, green} {
		require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(service), current)))
	}
}

func TestInfraNetwork_RetainedVotersUseStableServiceAndRemoveStaleEndpoints(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-retained-voters")
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
		Strategy: openbaov1alpha1.UpdateStrategyRollingUpdate,
	}
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true,
		GatewayRef: openbaov1alpha1.GatewayReference{
			Name: "traefik-gateway",
		},
		Hostname: "bao.example.local",
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, cluster); err != nil {
		t.Fatalf("get OpenBaoCluster: %v", err)
	}

	staleBlue := createLegacyService(t, cluster, "-public-blue")
	staleGreen := createLegacyService(t, cluster, "-public-green")

	updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
		status.Initialized = true
		status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
		status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
	})

	manager := networkingmanager.NewManager(newControllerClient(t), k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)
	if err := manager.Reconcile(ctx, logr.Discard(), cluster); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	mainSvcName := cluster.Name + infraPublicServiceSuffix
	mainSvc := &corev1.Service{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: mainSvcName}, mainSvc); err != nil {
		t.Fatalf("expected main external Service to exist: %v", err)
	}
	require.Equal(t, resourceidentity.ServicePodSelector(cluster), mainSvc.Spec.Selector)

	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: staleBlue.Name}, staleBlue); err == nil {
		t.Fatalf("expected stale blue Service to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get stale blue Service: %v", err)
	}
	staleGreenKey := types.NamespacedName{Namespace: namespace, Name: staleGreen.Name}
	if err := k8sClient.Get(ctx, staleGreenKey, staleGreen); err == nil {
		t.Fatalf("expected stale green Service to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get stale green Service: %v", err)
	}

	// Ensure HTTPRoute exists and references the main Service.
	route := &gatewayv1.HTTPRoute{}
	httpRouteName := cluster.Name + infraHTTPRouteSuffix
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: httpRouteName}, route); err != nil {
		t.Fatalf("expected HTTPRoute to exist: %v", err)
	}
	if len(route.Spec.Rules) == 0 || len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("expected HTTPRoute to have 1 backend, got %#v", route.Spec.Rules)
	}
	if string(route.Spec.Rules[0].BackendRefs[0].Name) != mainSvcName {
		t.Fatalf("expected HTTPRoute backend %q got %q", mainSvcName, route.Spec.Rules[0].BackendRefs[0].Name)
	}

	// Repair a selector left behind by a previous operator in place.
	uid := mainSvc.UID
	mainSvc.Spec.Selector[constants.LabelOpenBaoRevision] = "retired"
	require.NoError(t, newControllerClient(t).Update(ctx, mainSvc))
	require.NoError(t, manager.Reconcile(ctx, logr.Discard(), cluster))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(mainSvc), mainSvc))
	require.Equal(t, uid, mainSvc.UID)
	require.Equal(t, resourceidentity.ServicePodSelector(cluster), mainSvc.Spec.Selector)
}

func TestInfraNetwork_TLSRoute_CreatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-tlsroute")
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true,
		GatewayRef: openbaov1alpha1.GatewayReference{
			Name: "traefik-gateway",
		},
		Hostname:       "bao.example.local",
		TLSPassthrough: true,
		Annotations:    map[string]string{"route-annotation": testTrueString},
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)
	createCASecret(t, namespace, cluster.Name, []byte("ca-1"))

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	mainSvcName := cluster.Name + infraPublicServiceSuffix
	// TLSRoute is created for passthrough mode.
	tlsRoute := &gatewayv1.TLSRoute{}
	tlsRouteName := cluster.Name + infraTLSRouteSuffix
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: tlsRouteName}, tlsRoute); err != nil {
		t.Fatalf("expected TLSRoute to exist: %v", err)
	}
	if len(tlsRoute.Spec.Hostnames) != 1 || string(tlsRoute.Spec.Hostnames[0]) != "bao.example.local" {
		t.Fatalf("expected TLSRoute hostname %q, got %#v", "bao.example.local", tlsRoute.Spec.Hostnames)
	}
	if len(tlsRoute.Spec.Rules) != 1 || len(tlsRoute.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("expected TLSRoute to have 1 backend, got %#v", tlsRoute.Spec.Rules)
	}
	if string(tlsRoute.Spec.Rules[0].BackendRefs[0].Name) != mainSvcName {
		t.Fatalf(
			"expected TLSRoute backend Service %q, got %q",
			mainSvcName,
			tlsRoute.Spec.Rules[0].BackendRefs[0].Name,
		)
	}
	if tlsRoute.Annotations["route-annotation"] != testTrueString {
		t.Fatalf("expected TLSRoute annotation route-annotation=true, got %#v", tlsRoute.Annotations)
	}

	// HTTPRoute is mutually exclusive with TLSRoute.
	httpRoute := &gatewayv1.HTTPRoute{}
	httpRouteName := cluster.Name + infraHTTPRouteSuffix
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: httpRouteName}, httpRoute); err == nil {
		t.Fatalf("expected HTTPRoute to not exist when TLS passthrough is enabled")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get HTTPRoute: %v", err)
	}

	// BackendTLSPolicy is not needed for passthrough mode.
	backendTLS := &gatewayv1.BackendTLSPolicy{}
	backendTLSName := cluster.Name + infraBackendTLSPolicySuffix
	backendTLSKey := types.NamespacedName{Namespace: namespace, Name: backendTLSName}
	if err := k8sClient.Get(ctx, backendTLSKey, backendTLS); err == nil {
		t.Fatalf("expected BackendTLSPolicy to not exist when TLS passthrough is enabled")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get BackendTLSPolicy: %v", err)
	}

	// Switch back to HTTPRoute mode; TLSRoute should be deleted and HTTPRoute created.
	cluster.Spec.Gateway.TLSPassthrough = false
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling TLS passthrough error = %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: tlsRouteName}, tlsRoute); err == nil {
		t.Fatalf("expected TLSRoute to be deleted")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get TLSRoute: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: httpRouteName}, httpRoute); err != nil {
		t.Fatalf("expected HTTPRoute to exist after disabling TLS passthrough: %v", err)
	}
}

func TestInfraNetwork_BackendTLSPolicy_CreatesAndDeletes(t *testing.T) {
	namespace := newTestNamespace(t)

	cluster := newMinimalClusterObj(namespace, "infra-backend-tls-policy")
	cluster.Spec.Gateway = &openbaov1alpha1.GatewayConfig{
		Enabled: true,
		GatewayRef: openbaov1alpha1.GatewayReference{
			Name: "traefik-gateway",
		},
		Hostname: "bao.example.local",
	}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatalf("create OpenBaoCluster: %v", err)
	}
	createTLSSecret(t, namespace, cluster.Name)
	createCASecret(t, namespace, cluster.Name, []byte("ca-1"))

	controllerClient := newControllerClient(t)
	spec := newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	mainSvcName := cluster.Name + infraPublicServiceSuffix
	backendTLS := &gatewayv1.BackendTLSPolicy{}
	backendTLSName := cluster.Name + infraBackendTLSPolicySuffix
	backendTLSKey := types.NamespacedName{Namespace: namespace, Name: backendTLSName}
	if err := k8sClient.Get(ctx, backendTLSKey, backendTLS); err != nil {
		t.Fatalf("expected BackendTLSPolicy to exist: %v", err)
	}
	if len(backendTLS.Spec.TargetRefs) != 1 || string(backendTLS.Spec.TargetRefs[0].Name) != mainSvcName {
		t.Fatalf("expected BackendTLSPolicy target Service %q, got %#v", mainSvcName, backendTLS.Spec.TargetRefs)
	}
	expectedHostname := portopenbao.ComputeTLSServerName(cluster)
	if string(backendTLS.Spec.Validation.Hostname) != expectedHostname {
		t.Fatalf(
			"expected BackendTLSPolicy validation hostname %q, got %q",
			expectedHostname,
			backendTLS.Spec.Validation.Hostname,
		)
	}
	caName := cluster.Name + constants.SuffixTLSCA
	if len(backendTLS.Spec.Validation.CACertificateRefs) != 1 ||
		string(backendTLS.Spec.Validation.CACertificateRefs[0].Name) != caName {
		t.Fatalf(
			"expected BackendTLSPolicy CA ConfigMap ref %q, got %#v",
			caName,
			backendTLS.Spec.Validation.CACertificateRefs,
		)
	}

	// Disable BackendTLS; BackendTLSPolicy should be deleted.
	disabled := false
	cluster.Spec.Gateway.BackendTLS = &openbaov1alpha1.BackendTLSConfig{Enabled: &disabled}
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after disabling BackendTLS error = %v", err)
	}
	if err := k8sClient.Get(ctx, backendTLSKey, backendTLS); err == nil {
		t.Fatalf("expected BackendTLSPolicy to be deleted after disabling BackendTLS")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get BackendTLSPolicy: %v", err)
	}

	// Re-enable BackendTLS; BackendTLSPolicy should be recreated.
	enabled := true
	cluster.Spec.Gateway.BackendTLS = &openbaov1alpha1.BackendTLSConfig{Enabled: &enabled}
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after enabling BackendTLS error = %v", err)
	}
	if err := k8sClient.Get(ctx, backendTLSKey, backendTLS); err != nil {
		t.Fatalf("expected BackendTLSPolicy to exist after re-enabling: %v", err)
	}

	// Enabling TLS passthrough should remove BackendTLSPolicy (mutually exclusive concerns).
	cluster.Spec.Gateway.TLSPassthrough = true
	if err := k8sClient.Update(ctx, cluster); err != nil {
		t.Fatalf("update cluster: %v", err)
	}
	spec = newTestStatefulSetSpec(cluster)
	if err := reconcileClusterResources(ctx, discardLogger(), controllerClient, k8sScheme, cluster, spec); err != nil {
		t.Fatalf("Reconcile() after enabling TLS passthrough error = %v", err)
	}
	if err := k8sClient.Get(ctx, backendTLSKey, backendTLS); err == nil {
		t.Fatalf("expected BackendTLSPolicy to be deleted after enabling TLS passthrough")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get BackendTLSPolicy: %v", err)
	}
}

// Exercise defaulting, ownership and status persistence on the real API.
// A new API endpoint is not an installed grant even after the spec accepts it.
func TestInfraNetwork_RepairInstalledPolicies(t *testing.T) {
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *openbaov1alpha1.OpenBaoCluster) {
		c.Spec.Network = &openbaov1alpha1.NetworkConfig{APIServerEndpointIPs: []string{"192.0.2.23"}}
	})
	c := f.cluster
	key := client.ObjectKeyFromObject(c)
	require.NoError(t, k8sClient.Get(ctx, key, c))
	m := networkingmanager.NewManager(f.operator, k8sScheme, "openbao-operator-system", constants.PlatformKubernetes)
	require.NoError(t, m.Reconcile(ctx, logr.Discard(), c))
	grants := c.Status.InstalledNetworkGrants()
	require.NotEmpty(t, grants)
	require.NoError(t, k8sClient.Status().Update(ctx, c))
	get := func(name string) *networkingv1.NetworkPolicy {
		t.Helper()
		p := &networkingv1.NetworkPolicy{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: name}, p))
		return p
	}
	before := []*networkingv1.NetworkPolicy{get(key.Name + "-network-policy"), get(key.Name + "-jobs-network-policy")}
	for _, p := range before {
		require.NoError(t, f.operator.Delete(ctx, p))
	}
	require.NoError(t, k8sClient.Get(ctx, key, c))
	c.Spec.Network.APIServerEndpointIPs = append(c.Spec.Network.APIServerEndpointIPs, "192.0.2.24")
	require.NoError(t, k8sClient.Update(ctx, c))
	require.NoError(t, k8sClient.Get(ctx, key, c))
	require.Equal(t, grants, c.Status.InstalledNetworkGrants())
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), c))
	for _, p := range before {
		after := get(p.Name)
		require.NotEqual(t, p.UID, after.UID)
		require.Equal(t, p.Spec, after.Spec)
		require.True(t, metav1.IsControlledBy(after, c))
		require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), c))
		require.Equal(t, after.ResourceVersion, get(p.Name).ResourceVersion)
	}
}
