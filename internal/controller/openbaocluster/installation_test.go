package openbaocluster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func legacyInstallation(t *testing.T, version, current string, next app.Operation) (*lifecycleReconciler, *api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	scheme := newOpenBaoClusterTestScheme(t)
	cluster := migrationHoldCluster()
	cluster.UID = "installed"
	cluster.Spec.Version = version
	cluster.Status.CurrentVersion = current
	cluster.Spec.Upgrade = &api.UpgradeConfig{PreUpgradeSnapshot: true}
	cluster.Spec.ReconcilePolicies = false
	image := constants.GetOpenBaoImage("2.6.4")
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, UID: "older", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}, Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID), constants.AnnotationResolvedMainImage: image}}}
	sts.Spec.ServiceName = resourceidentity.HeadlessServiceName(cluster)
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	sts.Status = appsv1.StatefulSetStatus{CurrentRevision: "existing", UpdateRevision: "existing", Replicas: 1, ReadyReplicas: 1}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-0", Namespace: cluster.Namespace, UID: "old-pod", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, sts, pod).WithStatusSubresource(cluster).Build()
	infra := app.NewInfraReconciler(app.InfraDependencies{Kubernetes: app.InfraKubernetesRuntime{Client: k, APIReader: k, Scheme: scheme}})
	parent := &OpenBaoClusterReconciler{Client: k, ControllerRuntime: ControllerRuntime{SingleTenantMode: true, APIReader: k}, Applications: app.NewApplications(app.ApplicationsConfig{Client: k, APIReader: k, WorkloadPolicy: app.DefaultWorkloadResultPolicy(), WorkloadReconcilers: []app.SubReconciler{infra}, Operations: &app.Operations{Upgrade: next}})}
	return &lifecycleReconciler{parent: parent}, cluster, sts
}

func TestLifecycleWaitsForInstalledVersion(t *testing.T) {
	calls := 0
	r, cluster, sts := legacyInstallation(t, "2.6.5", "", func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
		calls++
		return recon.Result{}, nil
	})
	result, err := r.reconcileCluster(t.Context(), logr.Discard(), cluster, nil)
	require.NoError(t, err)
	require.Zero(t, calls)
	require.Positive(t, result.RequeueAfter)
	require.Empty(t, cluster.Status.CurrentVersion)
	require.NotNil(t, cluster.Status.Workload.LastError)
	require.Equal(t, constants.ReasonPrerequisitesMissing, cluster.Status.Workload.LastError.Reason)
	live := &appsv1.StatefulSet{}
	require.NoError(t, r.parent.Get(t.Context(), client.ObjectKeyFromObject(sts), live))
	require.Equal(t, sts.Spec, live.Spec)
	require.NoError(t, r.parent.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: sts.Spec.ServiceName}, &corev1.Service{}))
}

func TestLifecyclePollsDiscoveryAfterPermanentRejection(t *testing.T) {
	r, cluster, sts := legacyInstallation(t, "2.6.3", "2.6.4", nil)
	r.parent.SingleTenantMode = false
	for i := range 2 {
		// A new poll observes the API server's representation of timestamps.
		next := &api.OpenBaoCluster{}
		require.NoError(t, r.parent.Get(t.Context(), client.ObjectKeyFromObject(cluster), next))
		cluster = next
		result, err := r.reconcileWorkload(t.Context(), logr.Discard(), cluster, r.parent.Applications.StartPass(), nil)
		require.NoError(t, err)
		require.NotNil(t, cluster.Status.Workload.LastError)
		require.Equal(t, constants.ReasonDowngradeBlocked, cluster.Status.Workload.LastError.Reason)
		require.Equal(t, constants.RequeueStandard, result.RequeueAfter)
		peer := &corev1.Service{}
		require.NoError(t, r.parent.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: sts.Spec.ServiceName}, peer))
		if i == 0 {
			require.NoError(t, r.parent.Delete(t.Context(), peer))
		}
	}
}
