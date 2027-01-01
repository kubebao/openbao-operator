package upgrade

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRecordOutcomeKeepsTheLastConfirmedResult(t *testing.T) {
	t.Parallel()
	end := metav1.NewTime(time.Unix(200, 0))
	attempt := func(id string) *api.UpgradeProgress {
		return &api.UpgradeProgress{ExecutionID: id, FromVersion: "2.7.2", TargetVersion: "2.7.3"}
	}
	result := func(id string, outcome api.UpgradeOutcome) *api.UpgradeResult {
		return &api.UpgradeResult{ExecutionID: id, FromVersion: "2.7.2", TargetVersion: "2.7.3", Outcome: outcome}
	}
	failed := attempt("vp1.3.120.first." + strings.Repeat("a", 64))
	failed.Failure = &api.ControllerErrorStatus{At: &end, Reason: " VoterTimeout ", Message: "test-only failure detail"}
	failure := result("first", api.UpgradeFailed)
	failure.Reason, failure.FinishedAt = "VoterTimeout", &end
	completed := attempt("second")
	completed.CompletedAt = &end
	success := result("second", api.UpgradeSucceeded)
	success.FinishedAt = &end
	prepared := &api.RollingPreparation{Attempt: "prepared", FromVersion: "2.7.2", TargetVersion: "2.7.3"}
	replaced := prepared.DeepCopy()
	replaced.Attempt = "replacement"
	reserved := prepared.DeepCopy()
	reserved.SnapshotJob = "snapshot"

	for name, tc := range map[string]struct {
		before, after *api.UpgradeProgress
		prior, next   *api.RollingPreparation
		current       string
		want          *api.UpgradeResult
	}{
		"legacy checkpoint":        {after: attempt("")},
		"started":                  {after: attempt("first"), prior: prepared},
		"failed":                   {before: attempt(failed.ExecutionID), after: failed, want: failure},
		"failure kept on retry":    {before: failed, after: attempt("second"), want: failure},
		"version not yet recorded": {before: attempt("second"), after: completed},
		"succeeded":                {before: attempt("second"), after: completed, current: "2.7.3", want: success},
		"success kept on cleanup":  {before: completed, current: "2.7.3", want: success},
		"withdrawn":                {before: attempt("first"), want: result("first", api.UpgradeCancelled)},
		"preparation started":      {next: prepared},
		"snapshot reserved":        {prior: prepared, next: reserved},
		"preparation replaced":     {prior: prepared, next: replaced, want: result("prepared", api.UpgradeCancelled)},
		"preparation withdrawn":    {prior: prepared, want: result("prepared", api.UpgradeCancelled)},
		"late snapshot retired":    {before: attempt("first"), after: attempt("first"), prior: prepared},
	} {
		t.Run(name, func(t *testing.T) {
			earlier := result("earlier", api.UpgradeSucceeded)
			status := api.OpenBaoClusterStatus{CurrentVersion: "2.7.2", Upgrade: tc.after, LastUpgrade: earlier}
			if tc.current != "" {
				status.CurrentVersion = tc.current
			}
			status.SetRollingPreparation(tc.next)
			RecordOutcome(&status, tc.before, tc.prior)
			if tc.want == nil {
				tc.want = earlier
			}
			require.Equal(t, tc.want, status.LastUpgrade)
		})
	}
}
