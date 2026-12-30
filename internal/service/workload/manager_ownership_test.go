package workload

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestDeleteStatefulSetIfExistsRejectsUnownedStatefulSet(t *testing.T) {
	cluster := workloadOwnershipCluster()
	statefulSet := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, nil, 0)
	mgr := workloadOwnershipManager(cluster, statefulSet)

	err := mgr.DeleteStatefulSetIfExists(context.Background(), logr.Discard(), cluster, StatefulSetSpec{Name: statefulSet.Name})
	if err == nil || !strings.Contains(err.Error(), "requires OpenBaoCluster owner proof") {
		t.Fatalf("DeleteStatefulSetIfExists() error = %v, want owner proof error", err)
	}

	stored := &appsv1.StatefulSet{}
	if getErr := mgr.client.Get(context.Background(), client.ObjectKeyFromObject(statefulSet), stored); getErr != nil {
		t.Fatalf("expected unowned StatefulSet to remain: %v", getErr)
	}
}

func TestEnsureStatefulSetRejectsUnownedExistingStatefulSet(t *testing.T) {
	cluster := workloadOwnershipCluster()
	statefulSet := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, nil, 3)
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.TLSServerSecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}
	mgr := workloadOwnershipManager(cluster, tlsSecret, statefulSet)

	err := mgr.EnsureStatefulSet(context.Background(), logr.Discard(), cluster, "listener \"tcp\" {}", StatefulSetSpec{Name: statefulSet.Name})
	if err == nil || !strings.Contains(err.Error(), "requires OpenBaoCluster owner proof") {
		t.Fatalf("EnsureStatefulSet() error = %v, want owner proof error", err)
	}

	stored := &appsv1.StatefulSet{}
	if getErr := mgr.client.Get(context.Background(), client.ObjectKeyFromObject(statefulSet), stored); getErr != nil {
		t.Fatalf("expected unowned StatefulSet to remain: %v", getErr)
	}
	if len(stored.OwnerReferences) != 0 {
		t.Fatalf("expected unowned StatefulSet owner references to remain empty, got %#v", stored.OwnerReferences)
	}
}

func TestDeleteStatefulSetIfExistsAllowsOwnedStatefulSet(t *testing.T) {
	cluster := workloadOwnershipCluster()
	statefulSet := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 0)
	mgr := workloadOwnershipManager(cluster, statefulSet)

	if err := mgr.DeleteStatefulSetIfExists(context.Background(), logr.Discard(), cluster, StatefulSetSpec{Name: statefulSet.Name}); err != nil {
		t.Fatalf("DeleteStatefulSetIfExists() error = %v", err)
	}
	if err := mgr.client.Get(context.Background(), client.ObjectKeyFromObject(statefulSet), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected owned StatefulSet to be deleted, got error %v", err)
	}
}

func workloadOwnershipCluster() *openbaov1alpha1.OpenBaoCluster {
	cluster := newMinimalCluster("owned-workload", "default")
	cluster.UID = types.UID("owned-workload-uid")
	return cluster
}

func workloadOwnershipManager(cluster *openbaov1alpha1.OpenBaoCluster, objects ...client.Object) *Manager {
	builder := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cluster)
	if len(objects) > 0 {
		builder = builder.WithObjects(objects...)
	}
	c := builder.WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if obj.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
			obj.SetUID(types.UID(obj.GetName() + "-uid"))
			obj.SetGeneration(1)
		}
		return c.Create(ctx, obj, opts...)
	},
	}).Build()
	return NewManager(c, testScheme, "")
}

func workloadOwnershipStatefulSet(name, namespace string, ownerRef *metav1.OwnerReference, replicas int32) *appsv1.StatefulSet {
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(replicas),
		},
	}
	if ownerRef != nil {
		statefulSet.OwnerReferences = []metav1.OwnerReference{*ownerRef}
	}
	return statefulSet
}

func workloadOwnershipRef(cluster *openbaov1alpha1.OpenBaoCluster) *metav1.OwnerReference {
	controller := true
	return &metav1.OwnerReference{
		APIVersion: openbaov1alpha1.GroupVersion.String(),
		Kind:       "OpenBaoCluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
		Controller: &controller,
	}
}

func TestPublicationRejectsDecrement(t *testing.T) {
	for _, strategy := range []openbaov1alpha1.UpdateStrategyType{
		openbaov1alpha1.UpdateStrategyBlueGreen, openbaov1alpha1.UpdateStrategyRollingUpdate,
	} {
		t.Run(string(strategy), func(t *testing.T) {
			cluster := workloadOwnershipCluster()
			cluster.Status.AcceptedUpgradeStrategy = strategy
			cluster.Status.Initialized = true
			live := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 3)
			mgr := workloadOwnershipManager(cluster, live)
			err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "pending", StatefulSetSpec{Replicas: 2})
			require.ErrorContains(t, err, "cannot reduce StatefulSet")
			stored := &appsv1.StatefulSet{}
			require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(live), stored))
			require.EqualValues(t, 3, *stored.Spec.Replicas)
			configs := &corev1.ConfigMapList{}
			require.NoError(t, mgr.client.List(t.Context(), configs))
			require.Empty(t, configs.Items)
		})
	}
}

func TestVoterApplyRejectsConcurrentDigestPublication(t *testing.T) {
	ctx := t.Context()
	cluster := workloadOwnershipCluster()
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	sts := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 3)
	sts.UID = "voter-set"
	mgr := workloadOwnershipManager(cluster, sts)
	key := client.ObjectKeyFromObject(sts)
	require.NoError(t, mgr.client.Get(ctx, key, sts))
	desired := sts.DeepCopy()
	desired.Annotations = map[string]string{constants.AnnotationVoterTemplateVersion: "2.7.3"}

	// A partition write can save the digest between template planning and
	// the API request. Workload must replan against that new version.
	published := sts.DeepCopy()
	published.Annotations = map[string]string{constants.AnnotationVoterDigestSource: "original"}
	require.NoError(t, mgr.client.Update(ctx, published))
	_, err := mgr.applyStatefulSet(ctx, mgr.client, cluster, sts, desired)
	require.True(t, apierrors.IsConflict(err), "expected a conflict, got %v", err)
	require.NoError(t, mgr.client.Get(ctx, key, sts))
	require.Equal(t, "original", sts.Annotations[constants.AnnotationVoterDigestSource])
}
