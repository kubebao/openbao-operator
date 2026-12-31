package networking

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

func TestOptionalResourceDeletionPinsObservedUID(t *testing.T) {
	owner := newMinimalCluster("owner", "default")
	a := optionalCleanupAttempt{owner: string(owner.UID), uid: "observed-uid", version: "42"}
	err := a.manager(t).reconcileOptionalResource(t.Context(), owner, optionalResourceOptions{
		kind: "ConfigMap", apiVersion: "v1", logger: logr.Discard(),
		name:     types.NamespacedName{Namespace: "default", Name: "optional"},
		newEmpty: func() client.Object { return &corev1.ConfigMap{} },
	})
	require.NoError(t, err)
	require.Equal(t, 1, a.reads)
	require.Equal(t, 1, a.deletes)
	require.NotNil(t, a.match)
	require.Equal(t, types.UID("observed-uid"), ptr.Deref(a.match.UID, ""))
	require.Equal(t, "42", ptr.Deref(a.match.ResourceVersion, ""))
}

type optionalCleanupAttempt struct {
	owner, version    string
	uid               types.UID
	getErr, deleteErr error

	reads, deletes int
	key            client.ObjectKey
	gvk            schema.GroupVersionKind
	match          *metav1.Preconditions
}

func (a *optionalCleanupAttempt) manager(t *testing.T) *Manager {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			t.Fatal("cleanup read from the cache")
			return nil
		},
		Delete: func(_ context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			a.deletes++
			gvk, err := c.GroupVersionKindFor(obj)
			require.NoError(t, err)
			require.Equal(t, a.gvk, gvk)
			require.Equal(t, a.uid, obj.GetUID())
			require.Equal(t, a.version, obj.GetResourceVersion())
			require.Equal(t, a.key, client.ObjectKeyFromObject(obj))
			a.match = (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			return a.deleteErr
		},
	}).Build()
	reader := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			a.reads++
			a.key = key
			gvk, err := c.GroupVersionKindFor(obj)
			require.NoError(t, err)
			a.gvk = gvk
			obj.SetName(key.Name)
			obj.SetNamespace(key.Namespace)
			obj.SetAnnotations(map[string]string{constants.AnnotationOpenBaoOwnerUID: a.owner})
			obj.SetUID(a.uid)
			obj.SetResourceVersion(a.version)
			return a.getErr
		},
	})
	return NewManagerWithReader(c, reader, testScheme, "operators", "")
}

func TestOptionalResourceCleanupPinsLiveIdentity(t *testing.T) {
	// Specify the keys and kinds independently of the production builders.
	for _, tt := range []struct {
		kind, apiVersion, name string
		ensure                 func(*Manager, context.Context, logr.Logger, *api.OpenBaoCluster) error
		gateway                *api.GatewayConfig
	}{
		{"Ingress", "networking.k8s.io/v1", "bao", (*Manager).ensureIngress, nil},
		{"HTTPRoute", "gateway.networking.k8s.io/v1", "bao-httproute", (*Manager).ensureHTTPRoute,
			&api.GatewayConfig{Enabled: true}}, // Missing hostname and Gateway reference.
		{"TLSRoute", "gateway.networking.k8s.io/v1", "bao-tlsroute", (*Manager).ensureTLSRoute, nil},
		{"BackendTLSPolicy", "gateway.networking.k8s.io/v1", "bao-backend-tls-policy", (*Manager).ensureBackendTLSPolicy, nil},
		{"BackendTLSPolicy", "gateway.networking.k8s.io/v1", "bao-backend-tls-policy", (*Manager).ensureBackendTLSPolicy,
			&api.GatewayConfig{Enabled: true, TLSPassthrough: true, BackendTLS: &api.BackendTLSConfig{Enabled: ptr.To(true)}}},
		{"BackendTLSPolicy", "gateway.networking.k8s.io/v1", "bao-backend-tls-policy", (*Manager).ensureBackendTLSPolicy,
			&api.GatewayConfig{Enabled: true, BackendTLS: &api.BackendTLSConfig{Enabled: ptr.To(false)}}},
		{"ConfigMap", "v1", "bao-tls-ca", (*Manager).ensureGatewayCAConfigMap, nil},
		{"ServiceMonitor", "monitoring.coreos.com/v1", "bao-metrics", (*Manager).ensureWorkloadServiceMonitor, nil},
		{"CiliumNetworkPolicy", "cilium.io/v2", "bao-api-server", (*Manager).ensureCiliumAPIServerPolicy, nil},
	} {
		label := tt.kind
		if tt.gateway != nil && tt.gateway.TLSPassthrough {
			label += " passthrough"
		} else if tt.gateway != nil && tt.gateway.BackendTLS != nil {
			label += " disabled override"
		}
		for _, tc := range []struct {
			name, owner      string
			uid              types.UID
			version, wantErr string
		}{
			{"owned", "cluster-uid", "live-uid", "live-version", ""},
			{"foreign", "other-cluster", "live-uid", "live-version", "owner proof"},
			{"missing UID", "cluster-uid", "", "live-version", "UID and resourceVersion"},
			{"missing resourceVersion", "cluster-uid", "live-uid", "", "UID and resourceVersion"},
		} {
			t.Run(label+"/"+tc.name, func(t *testing.T) {
				cluster := newMinimalCluster("bao", "tenant")
				cluster.UID = "cluster-uid"
				cluster.Spec.TLS.Enabled = false
				cluster.Spec.Gateway = tt.gateway.DeepCopy()
				a := optionalCleanupAttempt{owner: tc.owner, uid: tc.uid, version: tc.version}
				err := tt.ensure(a.manager(t), t.Context(), logr.Discard(), cluster)
				require.Equal(t, 1, a.reads)
				require.Equal(t, client.ObjectKey{Namespace: "tenant", Name: tt.name}, a.key)
				require.Equal(t, schema.FromAPIVersionAndKind(tt.apiVersion, tt.kind), a.gvk)
				if tc.wantErr != "" {
					require.Zero(t, a.deletes)
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 1, a.deletes)
				require.NotNil(t, a.match)
				require.Equal(t, tc.uid, ptr.Deref(a.match.UID, ""))
				require.Equal(t, tc.version, ptr.Deref(a.match.ResourceVersion, ""))
			})
		}
	}
}

func TestOptionalResourceCleanupRejectsChangedOwner(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	observed := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "bao", UID: "original", ResourceVersion: "17",
		Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
	}}
	key := client.ObjectKeyFromObject(observed)
	live := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(observed.DeepCopy()).Build()
	deletes := 0
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(observed.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			changed := observed.DeepCopy()
			changed.Annotations[constants.AnnotationOpenBaoOwnerUID] = "other-cluster"
			require.NoError(t, live.Update(ctx, changed))
			require.Equal(t, observed.UID, changed.UID)
			require.NotEqual(t, observed.ResourceVersion, changed.ResourceVersion)
			return live.Delete(ctx, obj, opts...)
		},
	}).Build()
	m := NewManagerWithReader(c, live, testScheme, "operators", "")
	err := m.ensureIngress(t.Context(), logr.Discard(), cluster)
	require.True(t, apierrors.IsConflict(err), "delete error = %v", err)
	require.Equal(t, 1, deletes)
	err = m.ensureIngress(t.Context(), logr.Discard(), cluster)
	require.ErrorContains(t, err, "owner proof")
	require.Equal(t, 1, deletes)
	current := &networkingv1.Ingress{}
	require.NoError(t, live.Get(t.Context(), key, current))
	require.Equal(t, observed.UID, current.UID)
	require.Equal(t, "other-cluster", current.Annotations[constants.AnnotationOpenBaoOwnerUID])
}

func TestOptionalResourceCleanupErrors(t *testing.T) {
	missing := newHTTPRouteNoKindMatchError()
	resource := schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "backendtlspolicies"}
	notFound := apierrors.NewNotFound(resource, "bao-backend-tls-policy")
	endpoint := apierrors.NewGenericServerResponse(404, "get", resource, "bao-backend-tls-policy", "", 0, false)
	detail := errors.New("could not find the requested resource")
	unauthorized := apierrors.NewUnauthorized(detail.Error())
	unavailable := apierrors.NewServiceUnavailable(detail.Error())
	forbidden := apierrors.NewForbidden(resource, "bao-backend-tls-policy", detail)
	conflict := apierrors.NewConflict(resource, "bao-backend-tls-policy", detail)
	for _, target := range []struct {
		name                                  string
		ensure                                func(*Manager, context.Context, logr.Logger, *api.OpenBaoCluster) error
		passthrough                           bool
		wantMissingOnGet, wantMissingOnDelete error
	}{
		{"backend", (*Manager).ensureBackendTLSPolicy, false, nil, nil},
		{"passthrough", (*Manager).ensureBackendTLSPolicy, true, nil, missing},
		{"CA", (*Manager).ensureGatewayCAConfigMap, false, missing, missing},
		{"Cilium", (*Manager).ensureCiliumAPIServerPolicy, false, nil, nil},
	} {
		for _, tt := range []struct {
			name                    string
			getErr, deleteErr, want error
		}{
			{"missing API on read", missing, nil, target.wantMissingOnGet},
			{"missing API on delete", nil, missing, target.wantMissingOnDelete},
			{"absent on read", notFound, nil, nil},
			{"absent on delete", nil, notFound, nil},
			{"endpoint 404 on read", endpoint, nil, nil},
			{"endpoint 404 on delete", nil, endpoint, nil},
			{"unauthorized on read", unauthorized, nil, unauthorized},
			{"unavailable on delete", nil, unavailable, unavailable},
			{"conflict on read", conflict, nil, conflict},
			{"forbidden on read", forbidden, nil, forbidden},
			{"forbidden on delete", nil, forbidden, forbidden},
			{"conflict on delete", nil, conflict, conflict},
		} {
			t.Run(target.name+"/"+tt.name, func(t *testing.T) {
				cluster := newMinimalCluster("bao", "tenant")
				if target.passthrough {
					// Passthrough takes precedence over ordinary disabled cleanup.
					cluster.Spec.Gateway = &api.GatewayConfig{TLSPassthrough: true, BackendTLS: &api.BackendTLSConfig{Enabled: ptr.To(false)}}
				}
				a := optionalCleanupAttempt{owner: string(cluster.UID), uid: "observed", version: "17",
					getErr: tt.getErr, deleteErr: tt.deleteErr}
				err := target.ensure(a.manager(t), t.Context(), logr.Discard(), cluster)
				require.ErrorIs(t, err, tt.want)
				require.Equal(t, 1, a.reads)
				if tt.getErr != nil {
					require.Zero(t, a.deletes)
				} else {
					require.Equal(t, 1, a.deletes)
				}
				if apierrors.IsForbidden(tt.want) || apierrors.IsConflict(tt.want) {
					require.NotErrorIs(t, err, operatorerrors.ErrPermanentConfig)
					requeue, _ := operatorerrors.ShouldRequeue(err)
					require.True(t, requeue)
				}
			})
		}
	}
}

func TestOptionalResourceCleanupSkipsBackendPolicyWhenTLSIsOff(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Spec.TLS.Enabled = false
	cluster.Spec.Gateway = &api.GatewayConfig{Enabled: true}
	a := optionalCleanupAttempt{}
	require.NoError(t, a.manager(t).ensureBackendTLSPolicy(t.Context(), logr.Discard(), cluster))
	require.Zero(t, a.reads)
	require.Zero(t, a.deletes)
}

func TestGatewayCAConfigMapPreservedWhileWaitingForSecret(t *testing.T) {
	key := schema.GroupResource{Resource: "secrets"}
	for name, unavailable := range map[string]error{"absent": apierrors.NewNotFound(key, "bao-tls-ca"), "forbidden": apierrors.NewForbidden(key, "bao-tls-ca", nil)} {
		t.Run(name, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "tenant")
			cluster.Spec.Gateway = &api.GatewayConfig{Enabled: true, TLSPassthrough: true}
			requests := 0
			c := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					requests++
					require.IsType(t, &corev1.Secret{}, obj)
					require.Equal(t, client.ObjectKey{Namespace: "tenant", Name: "bao-tls-ca"}, key)
					return unavailable
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("must keep the CA ConfigMap")
					return nil
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("unexpected CA creation")
					return nil
				},
			}).Build()
			require.NoError(t, NewManager(c, testScheme, "operators", "").ensureGatewayCAConfigMap(t.Context(), logr.Discard(), cluster))
			require.Equal(t, 1, requests)
		})
	}
}
