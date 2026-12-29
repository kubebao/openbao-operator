package upgrade

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const nextRevision = "7dc39e31dcb4"

func TestRollingReportRetainsOnlyConfirmedResults(t *testing.T) {
	start := metav1.NewTime(time.Unix(100, 0))
	end := metav1.NewTime(time.Unix(200, 0))
	attempt := &api.UpgradeProgress{FromVersion: "2.4.0", TargetVersion: "2.4.1", StartedAt: &start}
	status := api.OpenBaoClusterStatus{CurrentVersion: "2.4.0", Upgrade: attempt}
	ReportRolling(&status, nil)
	require.Nil(t, status.Operations, "legacy progress has no execution identity")
	attempt.ExecutionID = "initial"
	ReportRolling(&status, nil)
	report := status.Operations.Upgrade
	require.Equal(t, api.UpgradeStageUpdatingVoters, report.Active.Stage)
	require.Equal(t, api.UpdateStrategyRollingUpdate, report.Active.Strategy)
	require.Nil(t, report.Last)
	attempt.Failure = &api.ControllerErrorStatus{At: &end, Reason: " VoterTimeout ", Message: "test-only failure detail"}
	ReportRolling(&status, nil)
	require.Nil(t, report.Active)
	require.Equal(t, api.UpgradeFailed, report.Last.Outcome)
	require.Equal(t, "VoterTimeout", report.Last.Reason)
	require.Equal(t, &end, report.Last.FinishedAt)
	failed := report.Last.DeepCopy()
	// A snapshot requested after the failure restarts readiness checks only.
	before := attempt.DeepCopy()
	attempt.StartedAt = &metav1.Time{Time: time.Unix(300, 0)}
	ReportRolling(&status, before)
	require.Equal(t, failed, report.Last)
	retry := attempt.DeepCopy()
	retry.StartedAt = &start
	retry.ExecutionID = "retry"
	retry.Failure = nil
	status.Upgrade = retry
	ReportRolling(&status, attempt)
	require.Equal(t, retry.ExecutionID, report.Active.ExecutionID)
	require.Equal(t, failed, report.Last)
	retry.CompletedAt = &end
	ReportRolling(&status, nil)
	require.Equal(t, failed, report.Last, "completion requires a matching installed version")
	status.CurrentVersion = "2.4.1"
	ReportRolling(&status, nil)
	require.Nil(t, report.Active)
	require.Equal(t, api.UpgradeSucceeded, report.Last.Outcome)
	require.Equal(t, retry.ExecutionID, report.Last.ExecutionID)
	require.Empty(t, report.Last.Reason)
	last := report.Last.DeepCopy()
	status.Upgrade = nil
	ReportRolling(&status, retry)
	require.Equal(t, last, report.Last)
	retry.ExecutionID = "cancelled"
	retry.CompletedAt = nil
	ReportRolling(&status, retry)
	require.Equal(t, api.UpgradeCancelled, report.Last.Outcome)
	require.Equal(t, "cancelled", report.Last.ExecutionID)
}

func TestRollingAttemptStartSurvivesReadinessRestart(t *testing.T) {
	start, failed, restarted := metav1.NewTime(time.Unix(100, 0)), metav1.NewTime(time.Unix(200, 0)), metav1.NewTime(time.Unix(300, 0))
	initial := &api.UpgradeProgress{ExecutionID: "initial", FromVersion: "2.4.0", TargetVersion: "2.4.1", StartedAt: &start}
	active := initial.DeepCopy()
	active.StartedAt = &restarted
	status := api.OpenBaoClusterStatus{CurrentVersion: "2.4.0", Upgrade: active}
	ReportRolling(&status, initial)
	require.Equal(t, &start, status.Operations.Upgrade.Active.StartedAt)
	ReportRolling(&status, active)
	require.Equal(t, &start, status.Operations.Upgrade.Active.StartedAt)
	// Recover a failed pre-report checkpoint after its timer has shifted.
	status.Operations = nil
	active.Failure = &api.ControllerErrorStatus{At: &failed, Reason: "VoterTimeout"}
	retry := active.DeepCopy()
	retry.ExecutionID = "after-recovery"
	retry.Failure = nil
	status.Upgrade = retry
	ReportRolling(&status, active)
	report := status.Operations.Upgrade
	require.Equal(t, initial.ExecutionID, report.Last.ExecutionID)
	require.Nil(t, report.Last.StartedAt)
	require.Equal(t, &failed, report.Last.FinishedAt)
	require.Equal(t, retry.ExecutionID, report.Active.ExecutionID)
	require.Equal(t, &restarted, report.Active.StartedAt)
}

func TestBlueGreenReportSeparatesHoldFromSync(t *testing.T) {
	start := metav1.NewTime(time.Unix(100, 0))
	later := metav1.NewTime(time.Unix(200, 0))
	c := &api.OpenBaoCluster{}
	c.Generation = 3
	c.Spec.Version = "2.5.0"
	c.Status.CurrentVersion = "2.4.0"
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, OperationID: "one", PreUpgradeSnapshotJobName: "snapshot"}
	observed := ReconcileResult{BlueGreen: &BlueGreenObservation{}}
	writes := 0
	writer := func(_ context.Context, cluster *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
		next := c.DeepCopy()
		if err := apply(next); err != nil {
			return err
		}
		writes++
		*c = *next
		cluster.Status = *next.Status.DeepCopy()
		return nil
	}
	commit := func(next *api.OpenBaoCluster) {
		t.Helper()
		require.NoError(t, CommitTransition(t.Context(), writer, c.DeepCopy(), next, observed))
	}
	commit(c.DeepCopy())
	require.Zero(t, writes, "a snapshot reservation has no confirmed target")
	next := c.DeepCopy()
	next.Status.BlueGreen = &api.BlueGreenStatus{OperationID: "one", Phase: api.PhaseDeployingGreen, GreenVersion: "2.4.1", GreenRevision: nextRevision, StartTime: &start, ManualPromotionRequired: true}
	commit(next)
	require.Equal(t, api.UpgradeStagePreparing, c.Status.Operations.Upgrade.Active.Stage)
	next = c.DeepCopy()
	next.Status.BlueGreen.Phase = api.PhaseSyncing
	next.Status.BlueGreen.StartTime = &later
	commit(next)
	active := c.Status.Operations.Upgrade.Active
	require.Equal(t, api.UpgradeStageSyncing, active.Stage)
	require.Equal(t, &start, active.StartedAt)
	require.Equal(t, "2.4.1", active.TargetVersion)
	require.Equal(t, "2.4.0", active.FromVersion)
	require.Equal(t, api.UpdateStrategyBlueGreen, active.Strategy)
	require.Nil(t, c.Status.Operations.Upgrade.Last)
	previous := c.DeepCopy()
	observed.BlueGreen.AwaitingPromotion = true
	commit(c.DeepCopy())
	require.Equal(t, api.UpgradeStageAwaitingPromotion, c.Status.Operations.Upgrade.Active.Stage)
	commit(c.DeepCopy())
	require.Equal(t, 3, writes, "repeated holds do not write status")
	require.ErrorContains(t, CommitTransition(t.Context(), writer, previous, previous.DeepCopy(), observed), "observation changed")
	observed.BlueGreen.AwaitingPromotion = false
	commit(c.DeepCopy())
	require.Equal(t, api.UpgradeStageSyncing, c.Status.Operations.Upgrade.Active.Stage)
	c.Status.BlueGreen.JobFailureCount = 1
	previous = c.DeepCopy()
	c.Generation++
	observed.BlueGreen.AwaitingPromotion = true
	require.ErrorContains(t, CommitTransition(t.Context(), writer, previous, previous.DeepCopy(), observed), "observation changed")
	// A successful executor retry resets the failure count on the same pass.
	next = previous.DeepCopy()
	next.Status.BlueGreen.JobFailureCount = 0
	require.ErrorContains(t, CommitTransition(t.Context(), writer, previous, next, observed), "observation changed")
	require.Equal(t, api.UpgradeStageSyncing, c.Status.Operations.Upgrade.Active.Stage)
	require.Equal(t, 4, writes)
}

func TestBlueGreenReportAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		phase    api.BlueGreenPhase
		expected api.UpgradeStage
		outcome  api.UpgradeOutcome
	}{
		{api.PhaseJoiningMesh, api.UpgradeStagePreparing, ""},
		{api.PhasePromoting, api.UpgradeStagePromoting, ""},
		{api.PhaseDemotingBlue, api.UpgradeStagePromoting, ""},
		{api.PhaseCleanup, api.UpgradeStageCleanup, api.UpgradeSucceeded},
		{api.PhaseRestoringReadReplicas, api.UpgradeStageCleanup, api.UpgradeSucceeded},
		{api.PhaseRollingBack, api.UpgradeStageRollingBack, api.UpgradeRolledBack},
		{api.PhaseRollbackCleanup, api.UpgradeStageRollingBack, api.UpgradeRolledBack},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			bg := &api.BlueGreenStatus{Phase: tc.phase, OperationID: "current", GreenVersion: "2.4.1", GreenRevision: nextRevision, BlueRevision: "blue", StartTime: &metav1.Time{}}
			if tc.phase == api.PhaseRestoringReadReplicas {
				bg.GreenRevision = ""
				bg.BlueRevision = nextRevision
			}
			status := &api.OpenBaoClusterStatus{CurrentVersion: "2.4.0", BlueGreen: bg}
			reportBlueGreen(status.DeepCopy(), status, BlueGreenObservation{})
			report := status.Operations.Upgrade
			require.Equal(t, tc.expected, report.Active.Stage)
			require.Nil(t, report.Active.StartedAt, "old phase time does not identify the start")
			require.Nil(t, report.Last)
			before := status.DeepCopy()
			status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "blue"}
			if tc.outcome == api.UpgradeSucceeded {
				status.BlueGreen.BlueRevision = nextRevision
				reportBlueGreen(before, status, BlueGreenObservation{})
				require.Nil(t, report.Last, "a revision alone does not confirm the installed version")
				status.BlueGreen.GreenVersion = "2.4.1"
			}
			reportBlueGreen(before, status, BlueGreenObservation{})
			require.Nil(t, report.Active, "an idle checkpoint cannot keep the last stage active")
			require.Nil(t, report.Last, "Idle alone cannot prove an outcome")
			reportBlueGreen(before, status, BlueGreenObservation{Outcome: tc.outcome})
			if tc.outcome == "" {
				require.Nil(t, report.Last)
				return
			}
			require.Equal(t, tc.outcome, report.Last.Outcome)
			require.Nil(t, report.Active)
			require.NotNil(t, report.Last.FinishedAt)
			require.Equal(t, "current", report.Last.ExecutionID)
			require.Equal(t, "2.4.1", report.Last.TargetVersion)
			last := report.Last.DeepCopy()
			status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseDeployingGreen, OperationID: "new", GreenVersion: "2.4.2"}
			reportBlueGreen(before, status, BlueGreenObservation{})
			require.Equal(t, "new", report.Active.ExecutionID)
			require.Equal(t, last, report.Last)
		})
	}
}

func TestMissingTargetRetiresOnlyTheMatchingReport(t *testing.T) {
	status := &api.OpenBaoClusterStatus{CurrentVersion: "2.4.0", BlueGreen: &api.BlueGreenStatus{OperationID: "one", Phase: api.PhaseSyncing, GreenVersion: "2.4.1"}}
	reportBlueGreen(status.DeepCopy(), status, BlueGreenObservation{AwaitingPromotion: true})
	last := &api.UpgradeResult{UpgradeExecution: api.UpgradeExecution{ExecutionID: "older", Strategy: api.UpdateStrategyRollingUpdate, FromVersion: "2.4.0", TargetVersion: "2.4.1"}, Outcome: api.UpgradeFailed}
	report := status.Operations.Upgrade
	report.Last = last
	require.Equal(t, api.UpgradeStageAwaitingPromotion, report.Active.Stage)
	before := status.DeepCopy()
	status.BlueGreen.GreenVersion = ""
	reportBlueGreen(before, status, BlueGreenObservation{})
	require.Nil(t, report.Active)
	require.Equal(t, last, report.Last)
	status.Upgrade = &api.UpgradeProgress{ExecutionID: "new", FromVersion: "2.4.0", TargetVersion: "2.4.2"}
	ReportRolling(status, nil)
	status.BlueGreen = nil
	reportBlueGreen(status.DeepCopy(), status, BlueGreenObservation{})
	require.Equal(t, "new", report.Active.ExecutionID, "the idle BlueGreen workflow does not clear rolling progress")
	require.Equal(t, last, report.Last)
}
