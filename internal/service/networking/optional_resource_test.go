package networking

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

func newHTTPRouteNoKindMatchError() error {
	return &meta.NoKindMatchError{
		GroupKind:        schema.GroupKind{Group: "gateway.networking.k8s.io", Kind: "HTTPRoute"},
		SearchedVersions: []string{"v1"},
	}
}

func newGatewayOptionalResourceOptions(degradeOnCRDMissing bool) optionalResourceOptions {
	return optionalResourceOptions{
		kind:                "HTTPRoute",
		apiVersion:          "gateway.networking.k8s.io/v1",
		enabled:             true,
		name:                client.ObjectKey{Namespace: "default", Name: "x"},
		logger:              logr.Discard(),
		degradeOnCRDMissing: degradeOnCRDMissing,
		newEmpty:            func() client.Object { return &gatewayv1.HTTPRoute{} },
		buildDesired: func() (client.Object, bool, error) {
			return &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"}}, true, nil
		},
	}
}

// Count cleanup reads separately from the ownership check inside applyResource.
// Each valid apply in these tests starts with an absent object and calls Create.
type optionalResourceFixture struct {
	cluster *api.OpenBaoCluster
	opts    optionalResourceOptions

	deleteErr, applyErr error
	appliedGVK          schema.GroupVersionKind
	getCalls            int
	deleteCalls         int
	applyCalls          int
}

func newOptionalResourceFixture(t *testing.T) *optionalResourceFixture {
	t.Helper()
	return &optionalResourceFixture{
		cluster: newMinimalCluster("cluster", "default"),
		opts: optionalResourceOptions{
			kind:              "ConfigMap",
			apiVersion:        "v1",
			name:              client.ObjectKey{Namespace: "default", Name: "x"},
			logger:            logr.Discard(),
			logKey:            "configmap",
			deleteDisabledMsg: "disabled; deleting",
			deleteInvalidMsg:  "invalid; deleting",
			newEmpty:          func() client.Object { return &corev1.ConfigMap{} },
			buildDesired: func() (client.Object, bool, error) {
				t.Fatalf("buildDesired should not be called")
				return nil, false, nil
			},
		},
	}
}

func (f *optionalResourceFixture) ownedMetadata() metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: "x", Namespace: "default", UID: "observed-uid", ResourceVersion: "17",
		Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(f.cluster.UID)},
	}
}

func (f *optionalResourceFixture) reconcile(t *testing.T, existing ...client.Object) error {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(existing...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			f.deleteCalls++
			if f.deleteErr != nil {
				return f.deleteErr
			}
			return c.Delete(ctx, obj, opts...)
		},
		Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			t.Fatal("unexpected apply to an existing resource")
			return nil
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			f.applyCalls++
			f.appliedGVK = obj.GetObjectKind().GroupVersionKind()
			if f.applyErr != nil {
				return f.applyErr
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	reader := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			f.getCalls++
			return c.Get(ctx, key, obj, opts...)
		},
	})
	m := NewManagerWithReader(c, reader, testScheme, "operators", "")
	return m.reconcileOptionalResource(t.Context(), f.cluster, f.opts)
}

func (f *optionalResourceFixture) requireCalls(t *testing.T, reads, deletes, applies int) {
	t.Helper()
	require.Equal(t, reads, f.getCalls, "cleanup reads")
	require.Equal(t, deletes, f.deleteCalls, "deletes")
	require.Equal(t, applies, f.applyCalls, "applies")
}

func TestReconcileOptionalResource_Disabled_NoopsWhenNotFound(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	require.NoError(t, f.reconcile(t))
	f.requireCalls(t, 1, 0, 0)
}

func TestReconcileOptionalResource_Disabled_DeletesWhenPresent(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	require.NoError(t, f.reconcile(t, &corev1.ConfigMap{ObjectMeta: f.ownedMetadata()}))
	f.requireCalls(t, 1, 1, 0)
}

func TestReconcileOptionalResource_DisabledRejectsUnownedExistingResource(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts.name.Name = "cluster-config"
	obj := &corev1.ConfigMap{ObjectMeta: f.ownedMetadata()}
	obj.Name, obj.Annotations = "cluster-config", nil
	err := f.reconcile(t, obj)
	require.ErrorContains(t, err, "requires OpenBaoCluster owner proof")
	f.requireCalls(t, 1, 0, 0)
}

func TestReconcileOptionalResource_Enabled_InvalidConfig_DeletesWhenPresent(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts.enabled = true
	f.opts.buildDesired = func() (client.Object, bool, error) { return nil, false, nil }
	require.NoError(t, f.reconcile(t, &corev1.ConfigMap{ObjectMeta: f.ownedMetadata()}))
	f.requireCalls(t, 1, 1, 0)
}

func TestReconcileOptionalResource_Enabled_ValidConfig_Applies(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts.enabled = true
	f.opts.buildDesired = func() (client.Object, bool, error) {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"}}, true, nil
	}
	require.NoError(t, f.reconcile(t))
	f.requireCalls(t, 0, 0, 1)
	require.Equal(t, schema.FromAPIVersionAndKind("v1", "ConfigMap"), f.appliedGVK)
}

func TestReconcileOptionalResource_Enabled_BuildError_Propagates(t *testing.T) {
	t.Parallel()
	buildErr := errors.New("boom")
	f := newOptionalResourceFixture(t)
	f.opts.enabled = true
	f.opts.buildDesired = func() (client.Object, bool, error) { return nil, false, buildErr }
	require.ErrorIs(t, f.reconcile(t), buildErr)
	f.requireCalls(t, 0, 0, 0)
}

func TestReconcileOptionalResource_CRDMissingOnApply_DegradesWhenConfigured(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts = newGatewayOptionalResourceOptions(true)
	f.applyErr = newHTTPRouteNoKindMatchError()
	require.ErrorIs(t, f.reconcile(t), ErrGatewayAPIMissing)
	f.requireCalls(t, 0, 0, 1)
}

func TestReconcileOptionalResource_CRDMissingOnApply_CanBeIgnored(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts = newGatewayOptionalResourceOptions(false)
	f.opts.ignoreCRDMissing = true
	f.applyErr = newHTTPRouteNoKindMatchError()
	require.NoError(t, f.reconcile(t))
	f.requireCalls(t, 0, 0, 1)
}

func TestReconcileOptionalResource_CRDMissingOnApply_DoesNotDegradeWhenDisabled(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts = newGatewayOptionalResourceOptions(false)
	f.applyErr = newHTTPRouteNoKindMatchError()
	err := f.reconcile(t)
	require.Error(t, err)
	require.ErrorIs(t, err, f.applyErr)
	require.NotErrorIs(t, err, ErrGatewayAPIMissing)
	f.requireCalls(t, 0, 0, 1)
}

func TestReconcileOptionalResource_CRDMissingOnDelete_IsIgnored(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts.kind, f.opts.apiVersion = "HTTPRoute", "gateway.networking.k8s.io/v1"
	f.opts.newEmpty = func() client.Object { return &gatewayv1.HTTPRoute{} }
	f.deleteErr = errors.New("could not find the requested resource")
	existing := &gatewayv1.HTTPRoute{ObjectMeta: f.ownedMetadata()}
	require.NoError(t, f.reconcile(t, existing))
	f.requireCalls(t, 1, 1, 0)
}

func TestReconcileOptionalResource_NotFoundOnApply_DegradesWhenConfigured(t *testing.T) {
	t.Parallel()
	f := newOptionalResourceFixture(t)
	f.opts = newGatewayOptionalResourceOptions(true)
	f.applyErr = apierrors.NewNotFound(schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}, "x")
	require.ErrorIs(t, f.reconcile(t), ErrGatewayAPIMissing)
	f.requireCalls(t, 0, 0, 1)
}

// A conflict that quotes a discovery failure must reach the caller. The
// three resources handle a genuinely missing API differently.
func TestOptionalResourceApplyPropagatesConflict(t *testing.T) {
	for _, resource := range []struct {
		name   string
		ensure func(*Manager, context.Context, logr.Logger, *api.OpenBaoCluster) error
	}{
		{"HTTPRoute", (*Manager).ensureHTTPRoute},
		{"ServiceMonitor", (*Manager).ensureWorkloadServiceMonitor},
		{"CiliumNetworkPolicy", (*Manager).ensureCiliumAPIServerPolicy},
	} {
		for _, stage := range []string{"read", "create"} {
			t.Run(resource.name+"/"+stage, func(t *testing.T) {
				cluster := newMinimalCluster("bao", "tenant")
				cluster.Spec.Network = &api.NetworkConfig{APIServerEgress: &api.APIServerEgressConfig{Mode: "Cilium"}}
				cluster.Spec.Gateway = &api.GatewayConfig{
					Enabled: true, Hostname: "bao.example.org", GatewayRef: api.GatewayReference{Name: "edge"},
				}
				cluster.Spec.Observability = &api.ObservabilityConfig{
					Metrics: &api.MetricsConfig{Enabled: true, ServiceMonitor: &api.ServiceMonitorConfig{Enabled: true}},
				}
				key := schema.GroupResource{Resource: resource.name}
				conflict := apierrors.NewConflict(key, "bao", errors.New("could not find the requested resource"))
				var calls []string
				c := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						calls = append(calls, "read")
						if stage == "read" {
							return conflict
						}
						return apierrors.NewNotFound(key, "bao")
					},
					Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
						calls = append(calls, "create")
						return conflict
					},
				}).Build()
				err := resource.ensure(NewManager(c, testScheme, "operators", ""), t.Context(), logr.Discard(), cluster)
				require.ErrorIs(t, err, conflict)
				require.NotErrorIs(t, err, operatorerrors.ErrPermanentConfig)
				if stage == "read" {
					require.Equal(t, []string{"read"}, calls)
				} else {
					require.Equal(t, []string{"read", "create"}, calls)
				}
			})
		}
	}
}

func TestOptionalResourceApplyChecksExistingOwner(t *testing.T) {
	for _, owner := range []string{"cluster-uid", "foreign"} {
		t.Run(owner, func(t *testing.T) {
			cluster := newMinimalCluster("cluster", "default")
			cluster.UID = "cluster-uid"
			obj := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
				Name: "x", Namespace: "default", UID: "route-uid", ResourceVersion: "18",
				Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: owner},
			}}
			writes := 0
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(ctx context.Context, c client.WithWatch, cfg runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					writes++
					return c.Apply(ctx, cfg, opts...)
				},
			}).Build()
			m := NewManager(c, testScheme, "operators", "")
			err := m.reconcileOptionalResource(t.Context(), cluster, newGatewayOptionalResourceOptions(true))
			if owner == "foreign" {
				require.ErrorContains(t, err, "owner proof")
				require.Zero(t, writes)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, writes)
			}
			current := &gatewayv1.HTTPRoute{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), current))
			require.Equal(t, types.UID("route-uid"), current.UID)
			require.Equal(t, owner, current.Annotations[constants.AnnotationOpenBaoOwnerUID])
		})
	}
}
