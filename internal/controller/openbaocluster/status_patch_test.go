package openbaocluster

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
)

func TestHealthMetricsFollowSuccessfulStatusWrites(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Name = "health-gauges"
	cluster.Status.Phase = openbaov1alpha1.ClusterPhaseRunning
	cluster.Status.ReadyReplicas = 3
	cluster.Status.Voters = &openbaov1alpha1.VoterStatus{ReadyReplicas: ptr.To(int32(3))}
	t.Cleanup(observability.NewClusterMetrics(cluster.Namespace, cluster.Name).Clear)
	var writeErr error
	c := fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
			return writeErr
		},
	}).Build()
	r := &OpenBaoClusterReconciler{Client: c}
	require.NoError(t, r.patchStatusSSA(t.Context(), cluster))
	gauges := map[string]float64{"openbao_cluster_phase": 1, "openbao_cluster_ready_replicas": 3}
	require.Equal(t, gauges, healthGauges(t, cluster))

	writeErr = errors.New("failed status write")
	require.ErrorIs(t, r.updateStatusForPaused(t.Context(), logr.Discard(), cluster), writeErr)
	require.Equal(t, gauges, healthGauges(t, cluster))
	writeErr = nil
	require.NoError(t, r.updateStatusForPaused(t.Context(), logr.Discard(), cluster))
	require.Nil(t, cluster.Status.Voters)
	require.Equal(t, int32(3), cluster.Status.ReadyReplicas)
	delete(gauges, "openbao_cluster_ready_replicas")
	require.Equal(t, gauges, healthGauges(t, cluster))

	cluster.Status.Voters = &openbaov1alpha1.VoterStatus{ReadyReplicas: ptr.To(int32(0))}
	require.NoError(t, r.patchStatusSSA(t.Context(), cluster))
	gauges["openbao_cluster_ready_replicas"] = 0
	require.Equal(t, gauges, healthGauges(t, cluster))
	require.NoError(t, r.updateStatusForProfileNotSet(t.Context(), logr.Discard(), cluster))
	delete(gauges, "openbao_cluster_ready_replicas")
	require.Equal(t, gauges, healthGauges(t, cluster))
}

func healthGauges(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) map[string]float64 {
	t.Helper()
	families, err := controllermetrics.Registry.Gather()
	require.NoError(t, err)
	found := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "openbao_cluster_ready_replicas" && family.GetName() != "openbao_cluster_phase" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] != cluster.Namespace || labels["name"] != cluster.Name {
				continue
			}
			if phase := labels["phase"]; phase == "" || phase == string(cluster.Status.Phase) {
				found[family.GetName()] = metric.GetGauge().GetValue()
			}
		}
	}
	return found
}

func TestPatchStatusSSAPersistsObservedGeneration(t *testing.T) {
	scheme := newOpenBaoClusterTestScheme(t)
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Status.Phase = openbaov1alpha1.ClusterPhaseRunning
	cluster.Status.ReadyReplicas = cluster.Spec.Replicas
	cluster.Status.ReadReplicas = &openbaov1alpha1.ReadReplicaStatus{
		DesiredReplicas: 2,
		ReadyReplicas:   1,
		HealthyReplicas: 1,
		Storage: openbaov1alpha1.ReadReplicaStorageStatus{
			DesiredPVCs:      2,
			BoundPVCs:        1,
			StorageClassName: "fast-ssd",
		},
	}
	cluster.Status.CurrentVersion = cluster.Spec.Version

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		Build()

	reconciler := &OpenBaoClusterReconciler{Client: k8sClient}
	if err := reconciler.patchStatusSSA(context.Background(), cluster); err != nil {
		t.Fatalf("patchStatusSSA() error = %v", err)
	}

	if cluster.Status.ObservedGeneration != cluster.Generation {
		t.Fatalf("cluster.Status.ObservedGeneration = %d, want %d", cluster.Status.ObservedGeneration, cluster.Generation)
	}

	updated := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, updated); err != nil {
		t.Fatalf("Get() cluster error = %v", err)
	}
	if updated.Status.ObservedGeneration != cluster.Generation {
		t.Fatalf("persisted observedGeneration = %d, want %d", updated.Status.ObservedGeneration, cluster.Generation)
	}
	if updated.Status.Phase != openbaov1alpha1.ClusterPhaseRunning {
		t.Fatalf("persisted phase = %s, want %s", updated.Status.Phase, openbaov1alpha1.ClusterPhaseRunning)
	}
	if updated.Status.ReadReplicas == nil {
		t.Fatalf("persisted readReplicas = nil, want non-nil")
	}
	if updated.Status.ReadReplicas.Storage.StorageClassName != "fast-ssd" {
		t.Fatalf("persisted readReplicas.storage.storageClassName = %q, want %q", updated.Status.ReadReplicas.Storage.StorageClassName, "fast-ssd")
	}
	if updated.Status.ReadReplicas.HealthyReplicas != 1 {
		t.Fatalf("persisted readReplicas.healthyReplicas = %d, want 1", updated.Status.ReadReplicas.HealthyReplicas)
	}
}
