package upgrade

import (
	"strings"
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
	ReportRolling(&status, nil, nil)
	require.Nil(t, status.Operations, "legacy progress has no execution identity")
	attempt.ExecutionID = "initial"
	ReportRolling(&status, nil, nil)
	report := status.Operations.Upgrade
	require.Equal(t, api.UpgradeStageUpdatingVoters, report.Active.Stage)
	require.Equal(t, api.UpdateStrategyRollingUpdate, report.Active.Strategy)
	require.Nil(t, report.Last)
	attempt.Failure = &api.ControllerErrorStatus{At: &end, Reason: " VoterTimeout ", Message: "test-only failure detail"}
	ReportRolling(&status, nil, nil)
	require.Nil(t, report.Active)
	require.Equal(t, api.UpgradeFailed, report.Last.Outcome)
	require.Equal(t, "VoterTimeout", report.Last.Reason)
	require.Equal(t, &end, report.Last.FinishedAt)
	failed := report.Last.DeepCopy()
	// A snapshot requested after the failure restarts readiness checks only.
	before := attempt.DeepCopy()
	attempt.StartedAt = &metav1.Time{Time: time.Unix(300, 0)}
	ReportRolling(&status, before, nil)
	require.Equal(t, failed, report.Last)
	retry := attempt.DeepCopy()
	retry.StartedAt = &start
	retry.ExecutionID = "retry"
	retry.Failure = nil
	status.Upgrade = retry
	ReportRolling(&status, attempt, nil)
	require.Equal(t, retry.ExecutionID, report.Active.ExecutionID)
	require.Equal(t, failed, report.Last)
	retry.CompletedAt = &end
	ReportRolling(&status, nil, nil)
	require.Equal(t, failed, report.Last, "completion requires a matching installed version")
	status.CurrentVersion = "2.4.1"
	ReportRolling(&status, nil, nil)
	require.Nil(t, report.Active)
	require.Equal(t, api.UpgradeSucceeded, report.Last.Outcome)
	require.Equal(t, retry.ExecutionID, report.Last.ExecutionID)
	require.Empty(t, report.Last.Reason)
	last := report.Last.DeepCopy()
	status.Upgrade = nil
	ReportRolling(&status, retry, nil)
	require.Equal(t, last, report.Last)
	retry.ExecutionID = "cancelled"
	retry.CompletedAt = nil
	ReportRolling(&status, retry, nil)
	require.Equal(t, api.UpgradeCancelled, report.Last.Outcome)
	require.Equal(t, "cancelled", report.Last.ExecutionID)
	require.Nil(t, report.Last.FinishedAt)
}

func TestRollingAttemptStartSurvivesReadinessRestart(t *testing.T) {
	start, failed, restarted := metav1.NewTime(time.Unix(100, 0)), metav1.NewTime(time.Unix(200, 0)), metav1.NewTime(time.Unix(300, 0))
	initial := &api.UpgradeProgress{ExecutionID: "initial", FromVersion: "2.4.0", TargetVersion: "2.4.1", StartedAt: &start}
	active := initial.DeepCopy()
	active.StartedAt = &restarted
	status := api.OpenBaoClusterStatus{CurrentVersion: "2.4.0", Upgrade: active}
	ReportRolling(&status, initial, nil)
	require.Equal(t, &start, status.Operations.Upgrade.Active.StartedAt)
	ReportRolling(&status, active, nil)
	require.Equal(t, &start, status.Operations.Upgrade.Active.StartedAt)
	// Recover a failed pre-report checkpoint after its timer has shifted.
	status.Operations = nil
	active.Failure = &api.ControllerErrorStatus{At: &failed, Reason: "VoterTimeout"}
	retry := active.DeepCopy()
	retry.ExecutionID = "after-recovery"
	retry.Failure = nil
	status.Upgrade = retry
	ReportRolling(&status, active, nil)
	report := status.Operations.Upgrade
	require.Equal(t, initial.ExecutionID, report.Last.ExecutionID)
	require.Nil(t, report.Last.StartedAt)
	require.Equal(t, &failed, report.Last.FinishedAt)
	require.Equal(t, retry.ExecutionID, report.Active.ExecutionID)
	require.Equal(t, &restarted, report.Active.StartedAt)
}

func TestRollingReportSpansPreparationAndPublication(t *testing.T) {
	t.Parallel()
	for _, executionID := range []string{"accepted", "vp1.3.120.accepted." + strings.Repeat("a", 64)} {
		t.Run(executionID, func(t *testing.T) {
			p := &api.RollingPreparation{
				Attempt: "accepted", PoolUID: "voters", TargetHash: "target", FromVersion: "2.7.2", TargetVersion: "2.7.3",
			}
			s := api.OpenBaoClusterStatus{CurrentVersion: p.FromVersion}
			s.SetRollingPreparation(p)
			ReportRolling(&s, nil, nil)
			require.NotNil(t, s.Operations)
			report := s.Operations.Upgrade
			require.NotNil(t, report.Active)
			require.Zero(t, report.Active.VoterReplicas)
			require.Equal(t, api.UpgradeStagePreparing, report.Active.Stage)
			require.Nil(t, report.Active.StartedAt)
			require.Nil(t, report.Last)

			p.SnapshotJob = "reserved"
			ReportRolling(&s, nil, nil)
			require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
			require.Equal(t, p.Attempt, report.Active.ExecutionID)
			require.Nil(t, report.Active.StartedAt)
			p.SnapshotUID, p.SnapshotComplete = "worker", true
			ReportRolling(&s, nil, nil)
			require.Equal(t, api.UpgradeStagePreparing, report.Active.Stage)

			start := metav1.NewTime(time.Unix(100, 0))
			s.Upgrade = &api.UpgradeProgress{
				ExecutionID: executionID, FromVersion: p.FromVersion, TargetVersion: p.TargetVersion,
				StartedAt: &start, PreUpgradeSnapshotJobName: p.SnapshotJob,
				Inputs: &api.RollingUpgradeInputs{Replicas: 3},
			}
			s.SetRollingPreparation(nil)
			ReportRolling(&s, nil, p)
			require.Equal(t, api.UpgradeStageUpdatingVoters, report.Active.Stage)
			require.Equal(t, p.Attempt, report.Active.ExecutionID)
			require.Equal(t, &start, report.Active.StartedAt)
			require.EqualValues(t, 3, report.Active.VoterReplicas)
			require.Nil(t, report.Last)
			require.Equal(t, executionID, s.Upgrade.ExecutionID)
			s.CurrentVersion = p.TargetVersion
			end := metav1.NewTime(time.Unix(200, 0))
			s.Upgrade.CompletedAt = &end
			ReportRolling(&s, nil, nil)
			require.Nil(t, report.Active)
			require.Equal(t, api.UpgradeSucceeded, report.Last.Outcome)
			require.Equal(t, p.Attempt, report.Last.ExecutionID)
			require.EqualValues(t, 3, report.Last.VoterReplicas)
			require.Equal(t, &end, report.Last.FinishedAt)
		})
	}
}

func TestRollingReportNeedsAnAcceptedPreparation(t *testing.T) {
	t.Parallel()
	for _, p := range []*api.RollingPreparation{
		nil,
		{PoolUID: "pool", TargetHash: "hash", FromVersion: "a", TargetVersion: "b"},
		{Attempt: "id", PoolUID: "pool", TargetHash: "hash", TargetVersion: "b"},
		{Attempt: "id", PoolUID: "pool", TargetHash: "hash", FromVersion: "a"},
		{Attempt: "id", TargetHash: "hash", FromVersion: "a", TargetVersion: "b"},
		{Attempt: "id", PoolUID: "pool", FromVersion: "a", TargetVersion: "b"},
	} {
		s := api.OpenBaoClusterStatus{}
		s.SetRollingPreparation(p)
		ReportRolling(&s, nil, nil)
		require.Nil(t, s.Operations, "invalid preparation: %+v", p)
		s.SetRollingPreparation(nil)
		ReportRolling(&s, nil, p)
		require.Nil(t, s.Operations, "removing an invalid preparation: %+v", p)
	}
}

func TestRollingReportHoldsSnapshotWithoutCancellingTheAttempt(t *testing.T) {
	t.Parallel()
	p := &api.RollingPreparation{
		Attempt: "first", PoolUID: "pool", TargetHash: "hash", FromVersion: "a", TargetVersion: "b",
		SnapshotJob: "draining", SnapshotStopping: true,
	}
	s := api.OpenBaoClusterStatus{}
	s.SetRollingPreparation(p)
	ReportRolling(&s, nil, nil)
	report := s.Operations.Upgrade
	require.Equal(t, api.UpgradeStagePreparing, report.Active.Stage)
	require.Nil(t, report.Last)
	before := p.DeepCopy()
	p.SnapshotStopping, p.SnapshotJob = false, "replacement"
	ReportRolling(&s, nil, before)
	require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
	require.Nil(t, report.Last)
	s.SetRollingPreparation(nil)
	ReportRolling(&s, nil, p)
	require.Nil(t, report.Active)
	require.Equal(t, &api.UpgradeResult{
		UpgradeExecution: api.UpgradeExecution{
			ExecutionID: "first", Strategy: api.UpdateStrategyRollingUpdate, FromVersion: "a", TargetVersion: "b",
		},
		Outcome: api.UpgradeCancelled,
	}, report.Last)
}

func TestRollingReportLateSnapshotRequiresThePublishedExecution(t *testing.T) {
	t.Parallel()
	id := "vp1.3.120.first." + strings.Repeat("a", 64)
	progress := &api.UpgradeProgress{ExecutionID: id, FromVersion: "a", TargetVersion: "b", CurrentPartition: 3}
	p := &api.RollingPreparation{
		Attempt: id, PoolUID: "pool", TargetHash: "hash", FromVersion: "a", TargetVersion: "b", SnapshotJob: "reserved",
	}
	s := api.OpenBaoClusterStatus{Upgrade: progress}
	s.SetRollingPreparation(p)
	ReportRolling(&s, progress, nil)
	report := s.Operations.Upgrade
	require.Equal(t, "first", report.Active.ExecutionID)
	require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
	for name, change := range map[string]func(*api.OpenBaoClusterStatus){
		"public ID only":     func(s *api.OpenBaoClusterStatus) { s.RollingPreparation().Attempt = "first" },
		"wrong source":       func(s *api.OpenBaoClusterStatus) { s.RollingPreparation().FromVersion = "earlier" },
		"wrong target":       func(s *api.OpenBaoClusterStatus) { s.RollingPreparation().TargetVersion = "later" },
		"already complete":   func(s *api.OpenBaoClusterStatus) { s.RollingPreparation().SnapshotComplete = true },
		"receipt":            func(s *api.OpenBaoClusterStatus) { s.Upgrade.PreUpgradeSnapshotJobName = "pre-upgrade-backup-7" },
		"moved voter":        func(s *api.OpenBaoClusterStatus) { s.Upgrade.CompletedPods = []int32{2} },
		"partition released": func(s *api.OpenBaoClusterStatus) { s.Upgrade.CurrentPartition = 0 },
		"partial release": func(s *api.OpenBaoClusterStatus) {
			s.Upgrade.Inputs = &api.RollingUpgradeInputs{Replicas: 5}
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := s.DeepCopy()
			change(next)
			ReportRolling(next, progress, p)
			require.Equal(t, api.UpgradeStageUpdatingVoters, next.Operations.Upgrade.Active.Stage)
			require.Nil(t, next.Operations.Upgrade.Last)
		})
	}
	// Removing a late reservation leaves its execution active.
	s.SetRollingPreparation(nil)
	ReportRolling(&s, progress, p)
	require.Equal(t, "first", report.Active.ExecutionID)
	require.Equal(t, api.UpgradeStageUpdatingVoters, report.Active.Stage)
	require.Nil(t, report.Last)

	// A legacy reservation can use an internal key when the execution has no ID.
	s.Operations = nil
	p.Attempt, progress.ExecutionID = "legacy-transition", ""
	s.SetRollingPreparation(p)
	ReportRolling(&s, progress, nil)
	require.Nil(t, s.Operations)
}

func TestRollingReportKeepsPublishedIDThroughFailureAndRetry(t *testing.T) {
	t.Parallel()
	id := "vp1.3.120.first." + strings.Repeat("a", 64)
	progress := &api.UpgradeProgress{ExecutionID: id, FromVersion: "a", TargetVersion: "b", CurrentPartition: 3}
	s := api.OpenBaoClusterStatus{Upgrade: progress}
	// Earlier versions reported the full publication identity.
	report := upgradeReport(&s)
	report.Active = &api.ActiveUpgrade{UpgradeExecution: api.UpgradeExecution{
		ExecutionID: id, Strategy: api.UpdateStrategyRollingUpdate, FromVersion: "a", TargetVersion: "b",
	}}
	s.SetRollingPreparation(&api.RollingPreparation{
		Attempt: id, PoolUID: "pool", TargetHash: "hash", FromVersion: "a", TargetVersion: "b", SnapshotJob: "late",
	})
	ReportRolling(&s, progress, nil)
	require.Equal(t, id, report.Active.ExecutionID)
	require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
	progress.Failure = &api.ControllerErrorStatus{Reason: "VoterTimeout"}
	ReportRolling(&s, progress, nil)
	require.Nil(t, report.Active)
	require.Equal(t, id, report.Last.ExecutionID)
	require.Equal(t, api.UpgradeFailed, report.Last.Outcome)
	require.Nil(t, report.Last.FinishedAt)
	failed := report.Last.DeepCopy()
	s.SetRollingPreparation(nil)
	s.Upgrade = &api.UpgradeProgress{
		ExecutionID: "vp1.4.120.retry." + strings.Repeat("b", 64), FromVersion: "a", TargetVersion: "b",
	}
	ReportRolling(&s, progress, nil)
	require.Equal(t, failed, report.Last)
	require.Equal(t, "retry", report.Active.ExecutionID)
}

func TestRollingReportOmitsUnknownStartAfterLateReceipt(t *testing.T) {
	t.Parallel()
	progress := &api.UpgradeProgress{ExecutionID: "older", FromVersion: "a", TargetVersion: "b", CurrentPartition: 3}
	before := progress.DeepCopy()
	s := api.OpenBaoClusterStatus{Upgrade: progress}
	ReportRolling(&s, before, nil)
	restarted := metav1.NewTime(time.Unix(300, 0))
	progress.StartedAt = &restarted
	progress.PreUpgradeSnapshotJobName = "pre-upgrade-backup-7"
	ReportRolling(&s, before, nil)
	require.Nil(t, s.Operations.Upgrade.Active.StartedAt, "a new readiness deadline cannot date the original execution")
	ReportRolling(&s, progress, nil)
	require.Nil(t, s.Operations.Upgrade.Active.StartedAt, "later writes must preserve the unknown start")
}
