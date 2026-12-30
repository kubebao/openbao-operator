package upgrade

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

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
