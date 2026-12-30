package openbaocluster

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
)

func newHealthStore(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) client.WithWatch {
	t.Helper()
	t.Cleanup(observability.NewClusterMetrics(cluster.Namespace, cluster.Name).Clear)
	return fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).
		WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).Build()
}

func TestUpdateStatusRequiresApplications(t *testing.T) {
	reconciler := &OpenBaoClusterReconciler{}
	_, err := reconciler.updateStatus(t.Context(), logr.Discard(), newOpenBaoClusterStatusTestObject())
	if err == nil || !strings.Contains(err.Error(), "applications are not configured") {
		t.Fatalf("updateStatus() error = %v, want applications configuration error", err)
	}
}

func TestUpdateStatusReconcilesPrerequisiteConditions(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	k8sClient := newHealthStore(t, cluster)
	reconciler := &OpenBaoClusterReconciler{
		Client:       k8sClient,
		Applications: newStatusTestApplications(k8sClient, k8sClient.Scheme()),
	}

	if _, err := reconciler.updateStatus(t.Context(), logr.Discard(), cluster); err != nil {
		t.Fatalf("updateStatus() error = %v", err)
	}

	tlsReady := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionTLSReady))
	if tlsReady == nil || tlsReady.Reason != "TLSSecretMissing" {
		t.Fatalf("TLSReady condition = %#v, want TLSSecretMissing", tlsReady)
	}
	if meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionProductionReady)) == nil {
		t.Fatal("expected normal status policy to run after prerequisite reconciliation")
	}

	persisted := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(t.Context(), types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, persisted); err != nil {
		t.Fatalf("Get() cluster error = %v", err)
	}
	if persisted.Status.ObservedGeneration != cluster.Generation {
		t.Fatalf("persisted observedGeneration = %d, want %d", persisted.Status.ObservedGeneration, cluster.Generation)
	}
	if condition := meta.FindStatusCondition(persisted.Status.Conditions, string(openbaov1alpha1.ConditionTLSReady)); condition == nil {
		t.Fatal("expected persisted TLSReady condition")
	}
}

func TestUpdateStatusForPaused(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	k8sClient := newHealthStore(t, cluster)
	reconciler := &OpenBaoClusterReconciler{Client: k8sClient}

	if err := reconciler.updateStatusForPaused(t.Context(), logr.Discard(), cluster); err != nil {
		t.Fatalf("updateStatusForPaused() error = %v", err)
	}
	if cluster.Status.Phase != openbaov1alpha1.ClusterPhaseInitializing {
		t.Fatalf("phase = %s, want Initializing", cluster.Status.Phase)
	}
	if cluster.Status.ObservedGeneration != cluster.Generation {
		t.Fatalf("observedGeneration = %d, want %d", cluster.Status.ObservedGeneration, cluster.Generation)
	}
	condition := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
	if condition == nil || condition.Reason != "Paused" {
		t.Fatalf("Available condition = %#v, want Paused", condition)
	}
}

func TestUpdateStatusForProfileNotSet(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Spec.Profile = ""
	k8sClient := newHealthStore(t, cluster)
	reconciler := &OpenBaoClusterReconciler{Client: k8sClient}

	if err := reconciler.updateStatusForProfileNotSet(t.Context(), logr.Discard(), cluster); err != nil {
		t.Fatalf("updateStatusForProfileNotSet() error = %v", err)
	}
	if cluster.Status.Phase != openbaov1alpha1.ClusterPhaseInitializing {
		t.Fatalf("phase = %s, want Initializing", cluster.Status.Phase)
	}
	if cluster.Status.ObservedGeneration != cluster.Generation {
		t.Fatalf("observedGeneration = %d, want %d", cluster.Status.ObservedGeneration, cluster.Generation)
	}
	condition := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionProductionReady))
	if condition == nil || condition.Reason != ReasonProfileNotSet {
		t.Fatalf("ProductionReady condition = %#v, want %s", condition, ReasonProfileNotSet)
	}
}

func TestStatusReadFailurePreservesLastObservation(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Name = "health-read-failure"
	cluster.UID = "cluster-uid"
	selector := labels.Set{
		"app.kubernetes.io/instance": cluster.Name, "app.kubernetes.io/managed-by": "openbao-operator",
		"openbao.org/cluster": cluster.Name, "openbao.org/component": "backup",
	}
	store := newHealthStore(t, cluster)
	readErr := errors.New("backup Job list unavailable")
	failed := true
	reads, writes := 0, 0
	c := interceptor.NewClient(store, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*batchv1.JobList); ok {
				reads++
				scope := (&client.ListOptions{}).ApplyOptions(opts)
				require.Equal(t, cluster.Namespace, scope.Namespace)
				require.Equal(t, selector.String(), scope.LabelSelector.String())
				if failed {
					return readErr
				}
			}
			return c.List(ctx, list, opts...)
		},
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			require.Equal(t, "status", sub)
			writes++
			return c.SubResource(sub).Apply(ctx, obj, opts...)
		},
	})
	r := &OpenBaoClusterReconciler{Client: c, Applications: app.NewApplications(app.ApplicationsConfig{
		Client: c, StatusDependencies: app.StatusDependencies{Reader: c, PoolReader: store},
		StatusIntegration: app.StatusIntegrationDependencies{Client: c, APIReader: store, Scheme: store.Scheme()},
	})}
	ctx := t.Context()
	read := func() *openbaov1alpha1.OpenBaoCluster {
		t.Helper()
		var stored openbaov1alpha1.OpenBaoCluster
		require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
		require.Equal(t, cluster.UID, stored.UID)
		return &stored
	}
	// Establish field ownership with the same writer that reports recovery.
	cluster.Status.Phase = openbaov1alpha1.ClusterPhaseRunning
	cluster.Status.Voters = &openbaov1alpha1.VoterStatus{ReadyReplicas: ptr.To(int32(1))}
	require.NoError(t, r.patchStatusSSA(ctx, cluster))
	accepted := read()
	require.Equal(t, openbaov1alpha1.ClusterPhaseRunning, accepted.Status.Phase)
	gauges := map[string]float64{"openbao_cluster_phase": 1, "openbao_cluster_ready_replicas": 1}
	require.Equal(t, gauges, healthGauges(t, cluster))

	// The Job changes while the cluster generation stays fixed.
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "active-backup", Namespace: cluster.Namespace, Labels: selector}}
	require.NoError(t, store.Create(ctx, job))
	cluster = accepted.DeepCopy()
	result, err := r.updateStatus(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, readErr)
	require.Zero(t, result)
	require.Equal(t, 1, reads)
	require.Equal(t, 1, writes)
	require.Equal(t, accepted.Status, cluster.Status)
	require.Equal(t, accepted, read())
	require.Equal(t, gauges, healthGauges(t, accepted))

	failed = false
	_, err = r.updateStatus(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, 2, reads)
	require.Equal(t, 2, writes)
	stored := read()
	require.NotEqual(t, accepted.ResourceVersion, stored.ResourceVersion)
	require.Equal(t, cluster.Generation, stored.Status.ObservedGeneration)
	require.Equal(t, openbaov1alpha1.ClusterPhaseBackingUp, stored.Status.Phase)
	condition := meta.FindStatusCondition(stored.Status.Conditions, "BackingUp")
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, stored.Generation, condition.ObservedGeneration)
	require.Equal(t, "Backup Job active-backup is running", condition.Message)
	previous := healthGauges(t, accepted)
	require.Contains(t, previous, "openbao_cluster_phase")
	require.Zero(t, previous["openbao_cluster_phase"])
	require.Equal(t, float64(1), healthGauges(t, stored)["openbao_cluster_phase"])
}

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
			metricLabels := map[string]string{}
			for _, label := range metric.GetLabel() {
				metricLabels[label.GetName()] = label.GetValue()
			}
			if metricLabels["namespace"] != cluster.Namespace || metricLabels["name"] != cluster.Name {
				continue
			}
			if phase := metricLabels["phase"]; phase == "" || phase == string(cluster.Status.Phase) {
				found[family.GetName()] = metric.GetGauge().GetValue()
			}
		}
	}
	return found
}

func TestPatchStatusSSAPersistsObservedGeneration(t *testing.T) {
	cluster := newOpenBaoClusterStatusTestObject()
	cluster.Status.Phase = openbaov1alpha1.ClusterPhaseRunning
	cluster.Status.ReadyReplicas = cluster.Spec.Replicas
	cluster.Status.ReadReplicas = &openbaov1alpha1.ReadReplicaStatus{
		DesiredReplicas: 2,
		ReadyReplicas:   ptr.To(int32(1)),
		HealthyReplicas: ptr.To(int32(1)),
		Storage: openbaov1alpha1.ReadReplicaStorageStatus{
			DesiredPVCs:      2,
			BoundPVCs:        1,
			StorageClassName: "fast-ssd",
		},
	}
	cluster.Status.CurrentVersion = cluster.Spec.Version

	k8sClient := newHealthStore(t, cluster)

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
	require.Equal(t, ptr.To(int32(1)), updated.Status.ReadReplicas.HealthyReplicas)
}

func TestSafetyNetRequeueAfter(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 123456789)
	gotA := safetyNetRequeueAfter(now)
	gotB := safetyNetRequeueAfter(now)
	if gotA != gotB {
		t.Fatalf("expected deterministic output for the same timestamp: %v vs %v", gotA, gotB)
	}

	tests := []time.Time{
		time.Unix(1700000000, 0),
		time.Unix(1700000000, 1),
		time.Unix(1700000000, int64(constants.RequeueSafetyNetJitter/2)),
		time.Unix(1700000000, int64(constants.RequeueSafetyNetJitter-1)),
	}
	for _, ts := range tests {
		got := safetyNetRequeueAfter(ts)
		minRequeue := constants.RequeueSafetyNetBase
		maxRequeue := constants.RequeueSafetyNetBase + constants.RequeueSafetyNetJitter
		if got < minRequeue || got >= maxRequeue {
			t.Fatalf("safetyNetRequeueAfter(%v)=%v, expected in [%v, %v)", ts, got, minRequeue, maxRequeue)
		}
	}
}

func TestSteadyStateStatusRefreshRequeueAfter(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 123456789)
	got := steadyStateStatusRefreshRequeueAfter(now)
	if got != constants.RequeueStandard {
		t.Fatalf("steadyStateStatusRefreshRequeueAfter(%v)=%v, want %v", now, got, constants.RequeueStandard)
	}
}
