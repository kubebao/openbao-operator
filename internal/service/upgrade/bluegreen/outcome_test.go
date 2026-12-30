package bluegreen

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestApplyOutcomeRejectsInvalidActions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome phaseOutcome
		message string
	}{
		{"missing next phase", advance(""), "advance outcome requires nextPhase"},
		{"zero duration", requeueAfterOutcome(0), "requeueAfter outcome requires after > 0"},
		{"negative duration", requeueAfterOutcome(-time.Second), "requeueAfter outcome requires after > 0"},
		{"missing rollback reason", rollback(""), "rollback outcome requires reason"},
		{"empty outcome", phaseOutcome{}, "unknown outcome kind"},
		{"unknown outcome", phaseOutcome{kind: "unknown"}, "unknown outcome kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			before := cluster.DeepCopy()
			result, err := (&Manager{}).applyOutcome(logr.Discard(), cluster, tc.outcome)
			require.ErrorContains(t, err, tc.message)
			require.Zero(t, result)
			require.Equal(t, before, cluster)
		})
	}
}

func TestApplyOutcome_StateTransitionInvariants(t *testing.T) {
	t.Parallel()
	base := newBlueGreenCluster()
	start := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	bg := base.Status.BlueGreen
	bg.Phase, bg.StartTime = openbaov1alpha1.PhaseJoiningMesh, &start
	bg.JobFailureCount, bg.LastJobFailure = 3, "join-mesh-job"
	mgr := &Manager{}

	for _, phase := range []openbaov1alpha1.BlueGreenPhase{openbaov1alpha1.PhaseSyncing, openbaov1alpha1.PhaseIdle} {
		t.Run(string(phase), func(t *testing.T) {
			cluster := base.DeepCopy()
			result, err := mgr.applyOutcome(logr.Discard(), cluster, advance(phase))
			require.NoError(t, err)
			after := cluster.Status.BlueGreen
			require.Equal(t, phase, after.Phase)
			require.Zero(t, after.JobFailureCount)
			require.Empty(t, after.LastJobFailure)
			if phase == openbaov1alpha1.PhaseIdle {
				require.Nil(t, after.StartTime)
				require.Zero(t, result)
			} else {
				require.NotNil(t, after.StartTime)
				require.True(t, start.Before(after.StartTime))
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			}
		})
	}

	for _, tc := range []struct {
		outcome phaseOutcome
		delay   time.Duration
	}{
		{hold(), 0},
		{done(), 0},
		{requeueAfterOutcome(7 * time.Second), 7 * time.Second},
	} {
		t.Run(string(tc.outcome.kind), func(t *testing.T) {
			cluster := base.DeepCopy()
			result, err := mgr.applyOutcome(logr.Discard(), cluster, tc.outcome)
			require.NoError(t, err)
			require.Equal(t, tc.delay, result.RequeueAfter)
			require.Equal(t, base, cluster)
		})
	}
}

func TestReconcilePhase_UnknownPhaseRejected(t *testing.T) {
	t.Parallel()
	cluster := newBlueGreenCluster()
	cluster.Status.BlueGreen.Phase = "invalid-phase"
	before := cluster.DeepCopy()
	mgr := &Manager{}
	outcome, err := mgr.reconcilePhase(t.Context(), logr.Discard(), cluster)
	require.ErrorContains(t, err, "unknown blue/green phase")
	require.Zero(t, outcome)
	result, err := mgr.applyOutcome(logr.Discard(), cluster, rollback("phase failure"))
	require.ErrorContains(t, err, "cannot recover an upgrade")
	require.Zero(t, result)
	require.Equal(t, before, cluster)
}
