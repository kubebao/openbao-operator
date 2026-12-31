package openbaocluster

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestUpgradeCheckScope(t *testing.T) {
	t.Parallel()
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "team", UID: "first", Generation: 1}}
	c.Status.Initialized = true
	c.Status.CurrentVersion = "2.7.3"
	s, _ := registrationPool(c, "", c.Status.CurrentVersion)
	s.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	requested := c.DeepCopy()
	requested.Namespace = "pending-switch"
	requested.UID = "second"
	requested.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	pending := c.DeepCopy()
	pending.Namespace = "pending-switch"
	pending.Name = "two"
	pending.UID = "third"
	pending.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen

	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, s, requested, pending).Build()
	n, err := CheckUpgrade(t.Context(), k, "team")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = CheckUpgrade(t.Context(), k, "")
	require.Equal(t, 3, n)
	require.ErrorContains(t, err, "pending-switch/one")
	require.ErrorContains(t, err, "pending-switch/two")
	require.NotContains(t, err.Error(), "team/one")
	n, err = CheckUpgrade(t.Context(), k, "empty")
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestUpgradeCheckRequiresCompleteAndCurrentReads(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "team", UID: "first"}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c).Build()
	for _, tc := range []struct {
		name  string
		hooks interceptor.Funcs
		want  string
	}{
		{"missing permissions", interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("list forbidden")
		}}, "list forbidden"},
		{"incomplete", interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			list.SetContinue("more")
			return nil
		}}, "incomplete"},
		{"concurrent change", interceptor.Funcs{Get: func(ctx context.Context, k client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := k.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			obj.SetResourceVersion("next")
			return nil
		}}, "changed during the upgrade check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CheckUpgrade(t.Context(), interceptor.NewClient(k, tc.hooks), "")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestUpgradeCheckRequiresRestoreCleanup(t *testing.T) {
	t.Parallel()
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "team", UID: "first", Generation: 1}}
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "openbaorestore/request", Message: "restore team/request"}
	held := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "two", Namespace: "team", UID: "second", Generation: 1,
		Annotations: map[string]string{constants.AnnotationRestoreHold: "pending"}}}
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, held).Build()
	n, err := CheckUpgrade(t.Context(), k, "")
	require.Equal(t, 2, n)
	require.ErrorContains(t, err, "team/one: finish restore recovery")
	require.ErrorContains(t, err, "team/two: finish restore recovery")
}

func TestUpgradeCheckReportsRefusedSettings(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	for want, set := range map[string]func(*api.OpenBaoClusterSpec){
		"spec.replicas":              func(s *api.OpenBaoClusterSpec) { s.Replicas = 16 },
		"spec.readReplicas.replicas": func(s *api.OpenBaoClusterSpec) { s.ReadReplicas = &api.ReadReplicaConfig{Replicas: 101} },
		"options.log_raw": func(s *api.OpenBaoClusterSpec) {
			s.Audit = []api.AuditDevice{{Type: "file", Path: "audit", Options: &apiextensionsv1.JSON{Raw: []byte(`{"file_path":"stdout","log_raw":true}`)}}}
		},
		"spec.unseal.pkcs11.runtime.env[PATH]": func(s *api.OpenBaoClusterSpec) {
			s.Unseal = &api.UnsealConfig{Type: "pkcs11", PKCS11: &api.PKCS11SealConfig{Lib: "/usr/lib/vendor.so",
				Runtime: &api.PKCS11RuntimeConfig{Env: []api.PKCS11RuntimeEnvVar{{Name: "PATH", SecretKey: "path"}}}}}
		},
	} {
		c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "team", UID: "first"}}
		k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c).Build()
		_, err := CheckUpgrade(t.Context(), k, "")
		require.NoError(t, err)
		set(&c.Spec)
		k = fake.NewClientBuilder().WithScheme(scheme).WithObjects(c).Build()
		_, err = CheckUpgrade(t.Context(), k, "")
		require.ErrorContains(t, err, "team/one")
		require.ErrorContains(t, err, want)
	}
}

func TestUpgradeCheckRefusesStepDownJobs(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "team", UID: "first"}}
	for _, field := range []string{
		"spec.upgrade.image", "spec.upgrade.jwtAuthRole", "spec.selfInit.oidc.additionalSubjects.upgrade",
	} {
		k := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.DeepCopy()).Build(), interceptor.Funcs{
			List: func(ctx context.Context, k client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := k.List(ctx, list, opts...); err != nil {
					return err
				}
				stored, ok := list.(*unstructured.UnstructuredList)
				if !ok {
					return nil
				}
				return unstructured.SetNestedField(stored.Items[0].Object, "custom", strings.Split(field, ".")...)
			},
		})
		_, err := CheckUpgrade(t.Context(), k, "")
		require.ErrorContains(t, err, "team/one: remove "+field)
	}

	c.Status.Upgrade = &api.UpgradeProgress{TargetVersion: "2.7.4"}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c).Build()
	_, err := CheckUpgrade(t.Context(), k, "")
	require.ErrorContains(t, err, "team/one: finish the OpenBao upgrade")
}
