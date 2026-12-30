package openbaocluster

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestPauseForTenantOnboardingValidatesHandoff(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-system")
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", "controller")
	tests := []struct {
		name   string
		mutate func(*rbacv1.RoleBinding)
		ready  bool
	}{
		{name: "expected binding", ready: true},
		{name: "wrong role name", mutate: func(b *rbacv1.RoleBinding) { b.RoleRef.Name = "other-role" }},
		{name: "ClusterRole reference", mutate: func(b *rbacv1.RoleBinding) { b.RoleRef.Kind = "ClusterRole" }},
		{name: "wrong role API group", mutate: func(b *rbacv1.RoleBinding) { b.RoleRef.APIGroup = "other.example" }},
		{name: "no subjects", mutate: func(b *rbacv1.RoleBinding) { b.Subjects = nil }},
		{name: "wrong account name", mutate: func(b *rbacv1.RoleBinding) { b.Subjects[0].Name = "other-controller" }},
		{name: "wrong account namespace", mutate: func(b *rbacv1.RoleBinding) { b.Subjects[0].Namespace = "other-system" }},
		{name: "user subject", mutate: func(b *rbacv1.RoleBinding) { b.Subjects[0].Kind = "User" }},
		{name: "wrong subject API group", mutate: func(b *rbacv1.RoleBinding) { b.Subjects[0].APIGroup = rbacv1.GroupName }},
		{name: "extra subject", mutate: func(b *rbacv1.RoleBinding) { b.Subjects = append(b.Subjects, b.Subjects[0]) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binding := tenantOnboardingBinding("operator-system", "controller")
			if tt.mutate != nil {
				tt.mutate(binding)
			}
			c := fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).WithObjects(binding).Build()
			parent := &OpenBaoClusterReconciler{Client: c}
			result, err, blocked := parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
			require.NoError(t, err)
			require.Equal(t, !tt.ready, blocked)
			if !tt.ready {
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
				// RoleRef is immutable in Kubernetes. Replace the binding rather
				// than relying on the fake client to accept an invalid repair.
				require.NoError(t, c.Delete(context.Background(), binding))
				require.NoError(t, c.Create(context.Background(), tenantOnboardingBinding("operator-system", "controller")))
				_, err, blocked = parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
				require.NoError(t, err)
				require.False(t, blocked, "repair must resume reconciliation")
			}
		})
	}
}

func TestTenantRoleBindingReadyInstallationIdentity(t *testing.T) {
	tests := []struct {
		name, podNamespace, operatorNamespace, accountName, wantNamespace, wantName string
	}{
		{name: "defaults", wantNamespace: "openbao-operator-system", wantName: "openbao-operator-controller"},
		{name: "operator namespace fallback", operatorNamespace: "fallback", wantNamespace: "fallback", wantName: "openbao-operator-controller"},
		{name: "Pod namespace wins", podNamespace: "pod-system", operatorNamespace: "fallback", accountName: "custom", wantNamespace: "pod-system", wantName: "custom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POD_NAMESPACE", tt.podNamespace)
			t.Setenv("OPERATOR_NAMESPACE", tt.operatorNamespace)
			t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", tt.accountName)
			binding := tenantOnboardingBinding(tt.wantNamespace, tt.wantName)
			require.True(t, tenantRoleBindingReady(binding))
			deletedAt := metav1.Now()
			binding.DeletionTimestamp = &deletedAt
			require.False(t, tenantRoleBindingReady(binding), "a deleting binding is not a completed handoff")
		})
	}
}

func TestPauseForTenantOnboardingReadAndBypass(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-system")
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", "controller")
	c := fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).Build()
	parent := &OpenBaoClusterReconciler{Client: c}
	result, err, blocked := parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
	require.NoError(t, err)
	require.True(t, blocked)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)

	injected := errors.New("onboarding read failed")
	parent.APIReader = interceptor.NewClient(c, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return injected
		},
	})
	_, err, blocked = parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
	require.ErrorIs(t, err, injected)
	require.True(t, blocked)

	parent.SingleTenantMode = true
	_, err, blocked = parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
	require.NoError(t, err)
	require.False(t, blocked)

	parent.SingleTenantMode = false
	parent.APIReader = fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).
		WithObjects(tenantOnboardingBinding("operator-system", "controller")).Build()
	_, err, blocked = parent.pauseForTenantOnboarding(context.Background(), logr.Discard(), "test", "tenant")
	require.NoError(t, err)
	require.False(t, blocked, "handoff must use the APIReader instead of a stale client")
}

func tenantOnboardingBinding(namespace, name string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: constants.TenantRoleBindingName, Namespace: "tenant"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: constants.TenantRoleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: name}},
	}
}

func TestReconcilers_PauseWhenTenantNamespaceProvisioningIsIncomplete(t *testing.T) {
	t.Parallel()

	for _, controller := range []string{"lifecycle", "status"} {
		t.Run(controller, func(t *testing.T) {
			t.Parallel()

			cluster, parent := newTenantOnboardingTestContext(t, false)
			var reconciler admissionRuntimeTestReconciler = &lifecycleReconciler{parent: parent}
			if controller == "status" {
				reconciler = &healthReconciler{parent: parent}
			}
			key := client.ObjectKeyFromObject(cluster)
			result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)

			var stored api.OpenBaoCluster
			require.NoError(t, parent.Get(t.Context(), key, &stored))
			require.Equal(t, cluster.UID, stored.UID)
			require.Equal(t, cluster.Finalizers, stored.Finalizers)
			require.Equal(t, cluster.Status, stored.Status)
		})
	}
}

func TestHealthReconciler_BypassesTenantOnboardingGateInSingleTenantMode(t *testing.T) {
	t.Parallel()

	cluster, parent := newTenantOnboardingTestContext(t, true)
	requirePausedHealth(t, cluster, parent)
}

func TestHealthReconciler_BypassesTenantOnboardingGateWhenRoleBindingExists(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OPERATOR_NAMESPACE", "")
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", "")
	binding := tenantOnboardingBinding("openbao-operator-system", "openbao-operator-controller")
	binding.Namespace = "default"
	cluster, parent := newTenantOnboardingTestContext(t, false, binding)
	requirePausedHealth(t, cluster, parent)
}

func requirePausedHealth(t *testing.T, cluster *api.OpenBaoCluster, parent *OpenBaoClusterReconciler) {
	t.Helper()

	key := client.ObjectKeyFromObject(cluster)
	var current api.OpenBaoCluster
	require.NoError(t, parent.Get(t.Context(), key, &current))
	current.Spec.Paused = true
	require.NoError(t, parent.Update(t.Context(), &current))

	result, err := (&healthReconciler{parent: parent}).Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result)

	var stored api.OpenBaoCluster
	require.NoError(t, parent.Get(t.Context(), key, &stored))
	require.Equal(t, cluster.UID, stored.UID)
	require.True(t, stored.Spec.Paused)
	require.Positive(t, stored.Generation)
	require.Equal(t, current.Generation, stored.Generation)
	require.Equal(t, stored.Generation, stored.Status.ObservedGeneration)
	available := meta.FindStatusCondition(stored.Status.Conditions, string(api.ConditionAvailable))
	require.NotNil(t, available)
	require.Equal(t, metav1.ConditionUnknown, available.Status)
	require.Equal(t, "Paused", available.Reason)
	require.Equal(t, stored.Generation, available.ObservedGeneration)
}

func newTenantOnboardingTestContext(t *testing.T, singleTenant bool, objects ...client.Object) (*api.OpenBaoCluster, *OpenBaoClusterReconciler) {
	t.Helper()

	scheme := newOpenBaoClusterTestScheme(t)
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Name = "tenant-onboarding"
	cluster.UID = "tenant-onboarding-uid"
	cluster.Spec.Version = "2.5.0"
	cluster.Spec.Image = "openbao/openbao:2.5.0"
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).
		WithObjects(cluster.DeepCopy()).WithObjects(objects...).Build()
	return cluster, &OpenBaoClusterReconciler{
		Client:            c,
		ControllerRuntime: ControllerRuntime{APIReader: c, SingleTenantMode: singleTenant},
		Applications:      newStatusTestApplications(c, scheme),
	}
}

func TestLifecycleReconciler_DeletionBypassesTenantOnboarding(t *testing.T) {
	t.Parallel()

	scheme := newOpenBaoClusterTestScheme(t)
	now := metav1.Now()
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "delete-without-onboarding",
			Namespace:         "tenant-a",
			UID:               "deleting-cluster-uid",
			Finalizers:        []string{api.OpenBaoClusterFinalizer},
			DeletionTimestamp: &now,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).Build()
	parent := &OpenBaoClusterReconciler{
		Client:            c,
		ControllerRuntime: ControllerRuntime{APIReader: c, SingleTenantMode: false},
		Applications:      newStatusTestApplications(c, scheme),
	}
	key := client.ObjectKeyFromObject(cluster)
	result, err := (&lifecycleReconciler{parent: parent}).Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result)

	var stored api.OpenBaoCluster
	err = c.Get(t.Context(), key, &stored)
	if !apierrors.IsNotFound(err) {
		require.NoError(t, err)
		require.Equal(t, cluster.UID, stored.UID)
		require.NotContains(t, stored.Finalizers, api.OpenBaoClusterFinalizer)
	}
}
