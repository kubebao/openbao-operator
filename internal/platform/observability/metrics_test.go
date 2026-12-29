package observability

import (
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestReconcileMetrics_Clear(t *testing.T) {
	for _, tc := range []struct {
		name, namespace, resource, controller string
	}{
		{name: "other namespace", namespace: "other", resource: "cluster", controller: "workload"},
		{name: "other resource", namespace: "ns", resource: "other", controller: "workload"},
		{name: "other controller", namespace: "ns", resource: "cluster", controller: "restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewReconcileMetrics("ns", "cluster", "workload")
			other := NewReconcileMetrics(tc.namespace, tc.resource, tc.controller)
			t.Cleanup(m.Clear)
			t.Cleanup(other.Clear)
			for _, helper := range []*ReconcileMetrics{m, other} {
				helper.ObserveDuration(0.5)
				helper.ObserveDuration(1)
				helper.IncrementError("FirstReason")
				helper.IncrementError("SecondReason")
			}
			before := gatherReconcileSeries(t, m)
			require.Len(t, before["openbao_reconcile_errors_total"], 2)
			histogram := before["openbao_reconcile_duration_seconds"][0].GetHistogram()
			require.Equal(t, uint64(2), histogram.GetSampleCount())
			require.Equal(t, 1.5, histogram.GetSampleSum())
			require.NotEmpty(t, histogram.GetBucket())
			otherBefore := gatherReconcileSeries(t, other)

			func() {
				defer m.ObserveDuration(2)
				defer m.IncrementError("DeferredError")
				m.Clear()
				m.Clear()
			}()
			require.Empty(t, gatherReconcileSeries(t, m))
			require.Equal(t, otherBefore, gatherReconcileSeries(t, other))

			// A replacement observed after cleanup starts with fresh counters.
			recreated := NewReconcileMetrics("ns", "cluster", "workload")
			t.Cleanup(recreated.Clear)
			recreated.ObserveDuration(3)
			recreated.IncrementError("FirstReason")
			m.Clear()
			m.ObserveDuration(4)
			m.IncrementError("LateError")
			after := gatherReconcileSeries(t, recreated)
			require.Len(t, after["openbao_reconcile_errors_total"], 1)
			require.Equal(t, 1.0, after["openbao_reconcile_errors_total"][0].GetCounter().GetValue())
			require.Equal(t, uint64(1), after["openbao_reconcile_duration_seconds"][0].GetHistogram().GetSampleCount())
		})
	}
}

func gatherReconcileSeries(t *testing.T, m *ReconcileMetrics) map[string][]*dto.Metric {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(reconcileDurationHistogram, reconcileErrorsTotal)
	families, err := registry.Gather()
	require.NoError(t, err)
	result := make(map[string][]*dto.Metric)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] == m.namespace && labels["name"] == m.name && labels["controller"] == m.controller {
				result[family.GetName()] = append(result[family.GetName()], metric)
			}
		}
	}
	return result
}

func TestClusterMetrics_ReadyReplicas(t *testing.T) {
	m := NewClusterMetrics("readiness", "serving")
	t.Cleanup(m.Clear)
	for _, missing := range []*openbaov1alpha1.VoterStatus{nil, {}} {
		ready := int32(3)
		voters := &openbaov1alpha1.VoterStatus{ReadyReplicas: &ready}
		m.SetReadyReplicas(voters)
		require.Equal(t, 3.0, testutil.ToFloat64(clusterReadyReplicasGauge.WithLabelValues(m.namespace, m.name)))
		m.SetReadyReplicas(missing)
		require.False(t, clusterReadyReplicasGauge.DeleteLabelValues(m.namespace, m.name))
		ready = 0
		m.SetReadyReplicas(voters)
		require.True(t, clusterReadyReplicasGauge.DeleteLabelValues(m.namespace, m.name))
	}
}

func TestClusterMetrics_SetPhase(t *testing.T) {
	tests := []struct {
		name   string
		phases []openbaov1alpha1.ClusterPhase
	}{
		{
			name: "phase transitions",
			phases: []openbaov1alpha1.ClusterPhase{
				openbaov1alpha1.ClusterPhaseInitializing,
				openbaov1alpha1.ClusterPhaseRunning,
				openbaov1alpha1.ClusterPhaseUpgrading,
				openbaov1alpha1.ClusterPhaseBackingUp,
				openbaov1alpha1.ClusterPhaseFailed,
				openbaov1alpha1.ClusterPhaseRunning,
			},
		},
		{
			name: "repeated phase",
			phases: []openbaov1alpha1.ClusterPhase{
				openbaov1alpha1.ClusterPhaseRunning,
				openbaov1alpha1.ClusterPhaseRunning,
			},
		},
		{
			name: "empty phase",
			phases: []openbaov1alpha1.ClusterPhase{
				"",
				openbaov1alpha1.ClusterPhaseRunning,
				"",
				openbaov1alpha1.ClusterPhaseInitializing,
			},
		},
		{
			name: "unrecognized phase",
			phases: []openbaov1alpha1.ClusterPhase{
				openbaov1alpha1.ClusterPhaseRunning,
				"Unrecognized",
				openbaov1alpha1.ClusterPhaseInitializing,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace, name := "ns", t.Name()
			t.Cleanup(NewClusterMetrics(namespace, name).Clear)
			for _, phase := range tt.phases {
				// Reconciliation creates a new helper for each update.
				NewClusterMetrics(namespace, name).SetPhase(phase)
				want := map[openbaov1alpha1.ClusterPhase]float64{
					openbaov1alpha1.ClusterPhaseInitializing: 0,
					openbaov1alpha1.ClusterPhaseRunning:      0,
					openbaov1alpha1.ClusterPhaseUpgrading:    0,
					openbaov1alpha1.ClusterPhaseBackingUp:    0,
					openbaov1alpha1.ClusterPhaseFailed:       0,
				}
				if _, known := want[phase]; known {
					want[phase] = 1
				}
				got := gatherClusterPhases(t, namespace, name)
				for knownPhase, value := range want {
					require.Equal(t, value, got[knownPhase], "active phase %q, exported phase %q", phase, knownPhase)
				}
				for exportedPhase := range got {
					require.Contains(t, want, exportedPhase, "only known phase labels are exported")
				}
			}
		})
	}
}

func TestClusterMetrics_PhaseIsolationAndClear(t *testing.T) {
	for _, tt := range []struct {
		name      string
		namespace string
		cluster   string
	}{
		{name: "same namespace", namespace: "ns", cluster: "other"},
		{name: "same name", namespace: "other-ns", cluster: "cluster"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := NewClusterMetrics("ns", "cluster")
			other := NewClusterMetrics(tt.namespace, tt.cluster)
			t.Cleanup(m.Clear)
			t.Cleanup(other.Clear)
			other.SetPhase(openbaov1alpha1.ClusterPhaseBackingUp)
			otherBefore := gatherClusterPhases(t, tt.namespace, tt.cluster)

			m.SetPhase(openbaov1alpha1.ClusterPhaseInitializing)
			m.SetPhase(openbaov1alpha1.ClusterPhaseRunning)
			require.Equal(t, otherBefore, gatherClusterPhases(t, tt.namespace, tt.cluster))

			m.Clear()
			m.Clear()
			require.Empty(t, gatherClusterPhases(t, "ns", "cluster"))
			require.Equal(t, otherBefore, gatherClusterPhases(t, tt.namespace, tt.cluster))
		})
	}
}

func gatherClusterPhases(t *testing.T, namespace, name string) map[openbaov1alpha1.ClusterPhase]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(clusterPhaseGauge)
	families, err := registry.Gather()
	require.NoError(t, err)
	phases := make(map[openbaov1alpha1.ClusterPhase]float64)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] == namespace && labels["name"] == name {
				phases[openbaov1alpha1.ClusterPhase(labels["phase"])] = metric.GetGauge().GetValue()
			}
		}
	}
	return phases
}

func TestReconcileMetrics_EmitsSeries(t *testing.T) {
	namespace := fmt.Sprintf("ns-%s", t.Name())
	name := fmt.Sprintf("name-%s", t.Name())
	controller := fmt.Sprintf("ctrl-%s", t.Name())

	durationBefore := testutil.CollectAndCount(reconcileDurationHistogram)
	errorsBefore := testutil.CollectAndCount(reconcileErrorsTotal)

	m := NewReconcileMetrics(namespace, name, controller)
	m.ObserveDuration(0.1)
	m.IncrementError("TestError")

	durationAfter := testutil.CollectAndCount(reconcileDurationHistogram)
	errorsAfter := testutil.CollectAndCount(reconcileErrorsTotal)

	if durationAfter != durationBefore+1 {
		t.Fatalf("expected reconcile duration series to increase by 1 (before=%d, after=%d)", durationBefore, durationAfter)
	}
	if errorsAfter != errorsBefore+1 {
		t.Fatalf("expected reconcile error series to increase by 1 (before=%d, after=%d)", errorsBefore, errorsAfter)
	}
}

func TestRestoreMetrics_EmitsSeries(t *testing.T) {
	namespace := fmt.Sprintf("ns-%s", t.Name())
	name := fmt.Sprintf("name-%s", t.Name())

	totalBefore := testutil.CollectAndCount(restoreTotal)
	successBefore := testutil.CollectAndCount(restoreSuccessTotal)
	failureBefore := testutil.CollectAndCount(restoreFailureTotal)
	durationBefore := testutil.CollectAndCount(restoreDurationHistogram)

	m := NewRestoreMetrics(namespace, name)
	m.RecordStarted()
	m.RecordSuccess(1.0)
	m.RecordFailureWithDuration(2.0)

	totalAfter := testutil.CollectAndCount(restoreTotal)
	successAfter := testutil.CollectAndCount(restoreSuccessTotal)
	failureAfter := testutil.CollectAndCount(restoreFailureTotal)
	durationAfter := testutil.CollectAndCount(restoreDurationHistogram)

	if totalAfter != totalBefore+1 {
		t.Fatalf("expected restore_total series to increase by 1 (before=%d, after=%d)", totalBefore, totalAfter)
	}
	if successAfter != successBefore+1 {
		t.Fatalf("expected restore_success_total series to increase by 1 (before=%d, after=%d)", successBefore, successAfter)
	}
	if failureAfter != failureBefore+1 {
		t.Fatalf("expected restore_failure_total series to increase by 1 (before=%d, after=%d)", failureBefore, failureAfter)
	}
	// RecordSuccess + RecordFailureWithDuration should create exactly one histogram series.
	if durationAfter != durationBefore+1 {
		t.Fatalf("expected restore duration histogram series to increase by 1 (before=%d, after=%d)", durationBefore, durationAfter)
	}
}

func TestClusterMetrics_ReadReplicaSeries(t *testing.T) {
	namespace := fmt.Sprintf("ns-%s", t.Name())
	name := fmt.Sprintf("name-%s", t.Name())

	desiredBefore := testutil.CollectAndCount(clusterReadReplicasDesiredGauge)
	readyBefore := testutil.CollectAndCount(clusterReadReplicasReadyGauge)
	registeredBefore := testutil.CollectAndCount(clusterReadReplicasRegisteredGauge)
	healthyBefore := testutil.CollectAndCount(clusterReadReplicasHealthyGauge)

	m := NewClusterMetrics(namespace, name)
	m.SetReadReplicaCounts(2, 2, 2, 1)

	desiredAfter := testutil.CollectAndCount(clusterReadReplicasDesiredGauge)
	readyAfter := testutil.CollectAndCount(clusterReadReplicasReadyGauge)
	registeredAfter := testutil.CollectAndCount(clusterReadReplicasRegisteredGauge)
	healthyAfter := testutil.CollectAndCount(clusterReadReplicasHealthyGauge)

	if desiredAfter != desiredBefore+1 {
		t.Fatalf("expected read replica desired series to increase by 1 (before=%d, after=%d)", desiredBefore, desiredAfter)
	}
	if readyAfter != readyBefore+1 {
		t.Fatalf("expected read replica ready series to increase by 1 (before=%d, after=%d)", readyBefore, readyAfter)
	}
	if registeredAfter != registeredBefore+1 {
		t.Fatalf("expected read replica registered series to increase by 1 (before=%d, after=%d)", registeredBefore, registeredAfter)
	}
	if healthyAfter != healthyBefore+1 {
		t.Fatalf("expected read replica healthy series to increase by 1 (before=%d, after=%d)", healthyBefore, healthyAfter)
	}

	m.Clear()
}
