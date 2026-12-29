package diagnose_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/client/diagnose"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func TestAvailabilityRequirement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		observed, condition int64
		status              evidence.ConditionStatus
		state               diagnose.RequirementState
		reason              string
		retry               bool
	}{
		{"available", 18, 18, evidence.ConditionTrue, diagnose.Satisfied, "available", false},
		{"unavailable", 18, 18, evidence.ConditionFalse, diagnose.Unmet, "unavailable", true},
		{"stale condition", 18, 17, evidence.ConditionTrue, diagnose.Incomplete, "available_generation_unconfirmed", true},
		{"future condition", 18, 19, evidence.ConditionTrue, diagnose.Incomplete, "available_generation_unconfirmed", false},
		{"stale resource", 17, 18, evidence.ConditionTrue, diagnose.Incomplete, "cluster_generation_unconfirmed", true},
		{"unknown", 18, 18, evidence.ConditionUnknown, diagnose.Incomplete, "available_unknown", true},
		{"missing", 18, 0, "", diagnose.Incomplete, "available_missing", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := input(t).Observation
			c.Generation, c.ObservedGeneration = integer(18), integer(tc.observed)
			c.ReadyReplicas = integer(3)
			if tc.status != "" {
				setConditions(c, condition("Available", tc.status, tc.condition))
			}
			view, err := diagnose.Inspect(*c, *c.Reference.CollectedAt.Value)
			want := evidence.ConditionUnknown
			if tc.state != diagnose.Incomplete {
				want = tc.status
			}
			if err != nil || view.Available != want {
				t.Fatalf("inspection and check disagree: %s (%v)", view.Available, err)
			}
			result := diagnose.CheckCluster(*c, diagnose.RequireAvailable)
			if result.State != tc.state || result.Reason != tc.reason || result.Retryable != tc.retry {
				t.Fatalf("unexpected result %+v", result)
			}
			if tc.status == evidence.ConditionFalse && (len(result.Findings) != 1 || result.Findings[0].Rule != diagnose.RuleAvailability) {
				t.Fatal("omitted confirmed availability finding")
			}
			if (len(result.Missing) > 0) != (tc.state == diagnose.Incomplete) {
				t.Fatal("missing evidence does not agree with result")
			}
		})
	}
}

func TestAvailabilityRetainsKnownFailureWithInconsistentTime(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	failed := condition("Available", evidence.ConditionFalse, 4)
	failed.LastTransitionAt = timestamp(c.Reference.CollectedAt.Value.Add(time.Minute))
	setConditions(c, failed)
	got := diagnose.CheckCluster(*c, diagnose.RequireAvailable)
	if got.State != diagnose.Incomplete || got.Retryable || len(got.Findings) != 1 || got.Findings[0].Validate() != nil {
		t.Fatalf("inconsistent time suppressed finding or established failure: %+v", got)
	}
}

func TestLatestBackupTestedRequirement(t *testing.T) {
	t.Parallel()
	a := text("sha256:" + strings.Repeat("a", 64))
	b := text("sha256:" + strings.Repeat("a", 63) + "b")
	missing := evidence.Text{State: evidence.ValueUnknown}
	bad := evidence.Text{State: evidence.ValueInvalid}
	for _, tc := range []struct {
		name                    string
		latest, tested, outcome evidence.Text
		state                   diagnose.RequirementState
		comparison              diagnose.SnapshotComparison
		nFindings               int
	}{
		{"passed", a, a, text("Passed"), diagnose.Satisfied, diagnose.SnapshotSame, 0},
		{"different final digit", a, b, text("Passed"), diagnose.Unmet, diagnose.SnapshotDifferent, 1},
		{"failed", a, a, text("Failed"), diagnose.Unmet, diagnose.SnapshotSame, 1},
		{"failed other", a, b, text("Failed"), diagnose.Unmet, diagnose.SnapshotDifferent, 2},
		{"unidentified failure", missing, a, text("Failed"), diagnose.Incomplete, diagnose.SnapshotUnknown, 1},
		{"invalid digest", a, bad, text("Passed"), diagnose.Incomplete, diagnose.SnapshotUnknown, 0},
		{"abbreviated", a, text("sha256:aaa"), text("Passed"), diagnose.Incomplete, diagnose.SnapshotUnknown, 0},
		{"no digest", a, missing, text("Passed"), diagnose.Incomplete, diagnose.SnapshotUnknown, 0},
		{"no outcome", a, a, missing, diagnose.Incomplete, diagnose.SnapshotSame, 0},
		{"unknown outcome", a, b, text("Future"), diagnose.Incomplete, diagnose.SnapshotDifferent, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := restoreTestInput(t).Observation
			c.Reference.Identity.Group, c.Reference.APIVersion = "kubebao.org", "kubebao.org/v1alpha1"
			c.Backup.SnapshotDigest, c.Backup.SnapshotKey = tc.latest, text("same-key")
			test := &c.Backup.RestoreTest
			test.LastOutcome, test.SnapshotDigest, test.SnapshotKey = tc.outcome, tc.tested, text("same-key")
			test.Conditions.Values[0].Status = evidence.ConditionTrue
			test.FinishedAt = c.Backup.LastSuccessAt
			got := diagnose.CheckCluster(*c, diagnose.RequireLatestBackupTested)
			if got.State != tc.state || got.SnapshotComparison != tc.comparison || len(got.Findings) != tc.nFindings {
				t.Fatalf("unexpected result: %+v", got)
			}
			for _, finding := range got.Findings {
				if err := finding.Validate(); err != nil {
					t.Fatal(err)
				}
			}
			test.Active = evidence.ObjectReported
			if again := diagnose.CheckCluster(*c, diagnose.RequireLatestBackupTested); !reflect.DeepEqual(got, again) {
				t.Fatal("an active test changed the last completed result")
			}
			out, err := json.Marshal(got)
			if err != nil || strings.Contains(string(out), "CANARY") || strings.Contains(string(out), "same-key") {
				t.Fatal("unexpected data in requirement output")
			}
		})
	}
}

func TestClusterRequirementNeedsSelectedObservation(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	c.Backup.SnapshotDigest = text("sha256:" + strings.Repeat("0", 64))
	if got := diagnose.CheckCluster(*c, diagnose.RequireLatestBackupTested); got.State != diagnose.Incomplete || !got.Retryable {
		t.Fatal("absence of a completed test cannot settle a check")
	}
	if got := diagnose.CheckCluster(*c, diagnose.Requirement("match")); got.State != diagnose.Incomplete || got.Retryable {
		t.Fatal("accepted a policy requirement on a cluster")
	}
	setConditions(c, condition("Available", evidence.ConditionTrue, 4))
	c.Reference.Identity.UID = ""
	if got := diagnose.CheckCluster(*c, diagnose.RequireAvailable); got.State != diagnose.Incomplete || got.Retryable {
		t.Fatal("availability accepted an unidentified cluster")
	}
}

func TestAvailabilityWaitNeedsValidTargetGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		generation, observed evidence.Integer
		retry                bool
	}{
		{integer(4), evidence.Integer{State: evidence.ValueUnknown}, true},
		{integer(4), evidence.Integer{State: evidence.ValueInvalid}, false},
		{integer(0), integer(0), false},
		{evidence.Integer{State: evidence.ValueUnknown}, integer(4), false},
	} {
		c := input(t).Observation
		c.Generation, c.ObservedGeneration, c.ReadyReplicas = tc.generation, tc.observed, integer(3)
		got := diagnose.CheckCluster(*c, diagnose.RequireAvailable)
		if got.State != diagnose.Incomplete || got.Retryable != tc.retry {
			t.Fatalf("unexpected generation decision %s, retry %t", got.Reason, got.Retryable)
		}
	}
}
