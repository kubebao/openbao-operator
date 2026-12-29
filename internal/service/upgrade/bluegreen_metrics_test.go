package upgrade

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

func greenMetrics(t *testing.T) *Metrics {
	t.Helper()
	m := NewMetrics("green", t.Name())
	t.Cleanup(m.Clear)
	return m
}

func TestGreenMetricsCommit(t *testing.T) {
	for _, phase := range []api.BlueGreenPhase{api.PhaseCleanup, api.PhaseRestoringReadReplicas} {
		for _, readBack := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/read-back=%t", phase, readBack), func(t *testing.T) {
				m := greenMetrics(t)
				labels := []string{m.namespace, m.name, string(api.UpdateStrategyBlueGreen)}
				started := metav1.NewTime(time.Now().Add(-time.Minute))
				run := api.UpgradeExecution{ExecutionID: "operation", Strategy: api.UpdateStrategyBlueGreen, FromVersion: "2.4.0", TargetVersion: "2.4.1", StartedAt: &started}
				c := &api.OpenBaoCluster{}
				c.Namespace, c.Name = m.namespace, m.name
				c.Spec.Version = "2.4.2" // A later request is already pending.
				c.Status = api.OpenBaoClusterStatus{Initialized: true, AcceptedUpgradeStrategy: run.Strategy, CurrentVersion: run.FromVersion,
					BlueGreen: &api.BlueGreenStatus{OperationID: run.ExecutionID, Phase: phase, GreenVersion: run.TargetVersion, BlueRevision: "winner"}}
				upgradeReport(&c.Status).Active = &api.ActiveUpgrade{UpgradeExecution: run, Stage: api.UpgradeStageCleanup}
				conflict := errors.New("write conflict")
				runner := Runner{Strategy: NewStrategyTransitionManager(nil),
					BlueGreen: func(_ context.Context, _ logr.Logger, obj *api.OpenBaoCluster) (ReconcileResult, error) {
						obj.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "winner", GreenVersion: run.TargetVersion}
						result := ReconcileResult{BlueGreen: &BlueGreenObservation{Outcome: api.UpgradeSucceeded}}
						result.RequeueAfter = time.Second
						return result, nil
					},
					Mutate: func(context.Context, *api.OpenBaoCluster, func(*api.OpenBaoCluster) error, adminops.OwnershipPolicy) error {
						return conflict
					},
				}
				_, err := runner.Reconcile(t.Context(), logr.Discard(), c.DeepCopy())
				require.ErrorIs(t, err, conflict)
				require.Zero(t, testutil.ToFloat64(upgradeSuccessTotalCounter.WithLabelValues(labels...)))
				conflict = adminops.ErrStatusWriteUnconfirmed
				_, err = runner.Reconcile(t.Context(), logr.Discard(), c.DeepCopy())
				require.ErrorIs(t, err, adminops.ErrStatusWriteUnconfirmed)
				require.Zero(t, testutil.ToFloat64(upgradeSuccessTotalCounter.WithLabelValues(labels...)))
				stored := c.DeepCopy()
				runner.Mutate = func(_ context.Context, obj *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
					if err := apply(stored); err != nil {
						return err
					}
					if !readBack {
						return fmt.Errorf("simulated failure: %w", adminops.ErrStatusReadBack)
					}
					obj.Status = *stored.Status.DeepCopy()
					return nil
				}
				_, err = runner.Reconcile(t.Context(), logr.Discard(), c)
				if !readBack {
					require.ErrorIs(t, err, adminops.ErrStatusReadBack)
					require.NotNil(t, c.Status.Operations.Upgrade.Active)
					c = stored.DeepCopy()
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, api.UpgradeSucceeded, c.Status.Operations.Upgrade.Last.Outcome)
				require.Equal(t, run.TargetVersion, c.Status.CurrentVersion)
				require.Equal(t, float64(UpgradeStatusSuccess), testutil.ToFloat64(upgradeStatusGauge.WithLabelValues(m.namespace, m.name)))
				require.Equal(t, 1.0, testutil.ToFloat64(upgradeSuccessTotalCounter.WithLabelValues(labels...)))
				require.Zero(t, testutil.ToFloat64(upgradeFailureTotalCounter.WithLabelValues(labels...)))
				duration := greenDuration(t, m, run)
				require.Equal(t, uint64(1), duration.GetSampleCount())
				require.Equal(t, c.Status.Operations.Upgrade.Last.FinishedAt.Sub(started.Time).Seconds(), duration.GetSampleSum())
			})
		}
	}
}

func greenDuration(t *testing.T, m *Metrics, run api.UpgradeExecution) *dto.Histogram {
	t.Helper()
	labels := []string{m.namespace, m.name, run.FromVersion, run.TargetVersion}
	t.Cleanup(func() { upgradeDurationHistogram.DeleteLabelValues(labels...) })
	histogram := upgradeDurationHistogram.WithLabelValues(labels...)
	metric, ok := histogram.(prometheus.Metric)
	require.True(t, ok)
	var result dto.Metric
	require.NoError(t, metric.Write(&result))
	return result.GetHistogram()
}

func TestGreenMetricsTrackTransitions(t *testing.T) {
	m := greenMetrics(t)
	labels := []string{m.namespace, m.name, string(api.UpdateStrategyBlueGreen)}
	before := &api.OpenBaoClusterStatus{Initialized: true}
	after := before.DeepCopy()
	after.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseDeployingGreen, GreenReplicas: 3}
	m.observeBlueGreen(before, after, "")
	require.Equal(t, 3.0, testutil.ToFloat64(upgradeTotalPodsGauge.WithLabelValues(m.namespace, m.name)))
	for _, phase := range []api.BlueGreenPhase{api.PhasePromoting, api.PhaseDemotingBlue, api.PhaseRollingBack, api.PhaseRollbackCleanup} {
		before = after.DeepCopy()
		after.BlueGreen.Phase = phase
		m.observeBlueGreen(before, after, "")
		if phase == api.PhaseDemotingBlue {
			before = after.DeepCopy()
			after.BlueGreen.LastJobFailure = "failed-demotion"
			m.observeBlueGreen(before, after, "")
		}
		// A resumed workflow sees the same checkpoint on both reads.
		m.observeBlueGreen(after, after, "")
	}
	before = after.DeepCopy()
	after.BlueGreen.Phase = api.PhaseIdle
	m.observeBlueGreen(before, after, api.UpgradeRolledBack)
	m.observeBlueGreen(after, after, "")
	require.Equal(t, 1.0, testutil.ToFloat64(upgradeTotalCounter.WithLabelValues(labels...)))
	require.Equal(t, 1.0, testutil.ToFloat64(upgradeStepDownCounter.WithLabelValues(m.namespace, m.name)))
	require.Equal(t, 1.0, testutil.ToFloat64(upgradeStepDownFailuresCounter.WithLabelValues(m.namespace, m.name)))
	require.Equal(t, 1.0, testutil.ToFloat64(upgradeRollbackTotalCounter.WithLabelValues(labels...)))
	require.Equal(t, 1.0, testutil.ToFloat64(upgradeFailureTotalCounter.WithLabelValues(labels...)))
	require.Equal(t, float64(UpgradeStatusFailed), testutil.ToFloat64(upgradeStatusGauge.WithLabelValues(m.namespace, m.name)))
	require.Zero(t, testutil.ToFloat64(upgradeTotalPodsGauge.WithLabelValues(m.namespace, m.name)))
}

func TestGreenDurationRequiresMatchingExecution(t *testing.T) {
	m := greenMetrics(t)
	start := metav1.NewTime(time.Unix(100, 0))
	end := metav1.NewTime(time.Unix(164, 0))
	last := &api.UpgradeResult{UpgradeExecution: api.UpgradeExecution{ExecutionID: "accepted", Strategy: api.UpdateStrategyBlueGreen, FromVersion: "2.4.0", TargetVersion: "2.4.1"}, Outcome: api.UpgradeRolledBack, FinishedAt: &end}
	ops := &api.ClusterOperationsStatus{Upgrade: &api.UpgradeReport{Last: last}}
	m.observeGreenDuration(last.ExecutionID, ops, last.Outcome) // Legacy attempt with no known start.
	last.StartedAt = &start
	m.observeGreenDuration("different", ops, last.Outcome)
	m.observeGreenDuration(last.ExecutionID, ops, api.UpgradeSucceeded)
	require.Zero(t, greenDuration(t, m, last.UpgradeExecution).GetSampleCount())
	m.observeGreenDuration(last.ExecutionID, ops, last.Outcome)
	require.Equal(t, 64.0, greenDuration(t, m, last.UpgradeExecution).GetSampleSum())
}
