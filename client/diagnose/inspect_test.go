package diagnose_test

import (
	"slices"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/client/diagnose"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func TestInspectCurrentTemplate(t *testing.T) {
	t.Parallel()
	unknown, yes, no := evidence.ConditionUnknown, evidence.ConditionTrue, evidence.ConditionFalse
	for _, tc := range []struct {
		name                   string
		observed, ack, updated int64
		status, want           evidence.ConditionStatus
	}{
		{"partial", 4, 4, 1, no, no},
		{"current", 4, 4, 3, yes, yes},
		{"stale voter condition", 4, 3, 3, yes, unknown},
		{"stale resource", 3, 4, 3, yes, unknown},
		{"inconsistent", 4, 4, 2, yes, unknown},
		{"unexpected replicas", 4, 4, 4, no, unknown},
		{"unknown", 4, 4, 0, unknown, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := input(t).Observation
			c.Reference.Identity.Group = "kubebao.org"
			c.Reference.APIVersion = "kubebao.org/v1alpha1"
			c.Generation, c.ObservedGeneration = integer(4), integer(tc.observed)
			c.DesiredReplicas, c.ReadyReplicas = integer(3), integer(3)
			c.Voters = &evidence.ActiveVoters{
				UpdatedReplicas: integer(tc.updated),
				Version:         text("2.7.0"),
				Initialized:     flag(true),
				SealedReplicas:  integer(0),
				ReportedLeader:  text("bao-0"),
			}
			setConditions(c, condition("Available", yes, 4), condition("VoterTemplateCurrent", tc.status, tc.ack))
			s, err := diagnose.Inspect(*c, *c.Reference.CollectedAt.Value)
			if err != nil || s.VoterTemplateCurrent != tc.want || (s.Available == yes) != (tc.observed == 4) {
				t.Fatalf("inspection = %+v, %v", s, err)
			}
		})
	}
}

func TestInspectRejectsExpiredAndFutureReads(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	for _, age := range []time.Duration{-time.Second, 6 * time.Minute} {
		if _, err := diagnose.Inspect(*c, c.Reference.CollectedAt.Value.Add(age)); err == nil {
			t.Errorf("accepted read age %s", age)
		}
	}
}

func TestInspectPriorUpgradeFailure(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	c.Reference.Identity.Group = "kubebao.org"
	c.Reference.APIVersion = "kubebao.org/v1alpha1"
	c.LastUpgrade = &evidence.UpgradeRecord{
		State:         evidence.ObjectReported,
		ExecutionID:   "before",
		Strategy:      "RollingUpdate",
		FromVersion:   "2.6.1",
		TargetVersion: "2.6.2",
		Outcome:       "Failed",
	}
	c.ActiveUpgrade = &evidence.UpgradeRecord{
		State:         evidence.ObjectReported,
		ExecutionID:   "retry",
		Strategy:      "RollingUpdate",
		FromVersion:   "2.6.1",
		TargetVersion: "2.6.2",
		Stage:         "UpdatingVoters",
	}
	copy := *c.ActiveUpgrade
	copy.ExecutionID = c.LastUpgrade.ExecutionID
	replay := *c
	replay.ActiveUpgrade = &copy
	if replay.Validate() == nil {
		t.Fatal("one execution cannot be active and finished")
	}
	s, err := diagnose.Inspect(*c, *c.Reference.CollectedAt.Value)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, f := range s.Findings {
		if f.Rule == diagnose.RuleUpgrade {
			count++
			if f.Validate() != nil || f.References[0].Field != "status.operations.upgrade.last" {
				t.Errorf("last: %+v", f)
			}
		}
	}
	if count != 1 {
		t.Errorf("expected one prior failure, found %d", count)
	}
}

func TestReadReplicaRegistrationUsesOneGeneration(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	c.Reference.Identity.Group = "kubebao.org"
	c.Reference.APIVersion = "kubebao.org/v1alpha1"
	c.ReadReplicas.Configuration = evidence.ObjectReported
	c.ReadReplicas.Desired = integer(1)
	old := condition("RaftMembershipReady", evidence.ConditionFalse, 4)
	for _, tc := range []struct {
		name   string
		states []evidence.Condition
		want   string
		gap    bool
	}{
		{
			"current",
			[]evidence.Condition{old, condition("ReadReplicasRegistered", evidence.ConditionFalse, 4)},
			"ReadReplicasRegistered", false,
		},
		{"prior operator", []evidence.Condition{old}, "RaftMembershipReady", false},
		{"out of date", []evidence.Condition{old, condition("ReadReplicasRegistered", evidence.ConditionTrue, 3)}, "", true},
		{"unconfirmed", []evidence.Condition{condition("ReadReplicasRegistered", evidence.ConditionUnknown, 4)}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setConditions(c, tc.states...)
			s, err := diagnose.Inspect(*c, *c.Reference.CollectedAt.Value)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range s.Findings {
				if f.Rule == diagnose.RuleCondition {
					got = append(got, f.Subsubject)
				}
			}
			if (tc.want == "" && len(got) != 0) || (tc.want != "" && (len(got) != 1 || got[0] != tc.want)) ||
				slices.Contains(s.Missing, diagnose.RuleCondition) != tc.gap {
				t.Fatalf("adverse conditions=%v missing=%v", got, s.Missing)
			}
		})
	}
}

func TestUnconfirmedUpgradeTimesDoNotHideARecordedFailure(t *testing.T) {
	t.Parallel()
	c := input(t).Observation
	c.Reference.Identity.Group = "kubebao.org"
	c.Reference.APIVersion = "kubebao.org/v1alpha1"
	at := *c.Reference.CollectedAt.Value
	next := at.Add(time.Minute)
	c.LastUpgrade = &evidence.UpgradeRecord{
		State: evidence.ObjectReported, ExecutionID: "last", Strategy: "RollingUpdate",
		FromVersion: "2.6.1", TargetVersion: "2.6.3", Outcome: "Failed", FinishedAt: &next,
	}
	result, err := diagnose.Inspect(*c, at)
	if err != nil || !slices.Contains(result.Missing, diagnose.RuleUpgrade) ||
		!slices.ContainsFunc(result.Findings, func(f diagnose.Finding) bool { return f.Rule == diagnose.RuleUpgrade }) {
		t.Fatalf("future completion: %+v, %v", result, err)
	}
}
