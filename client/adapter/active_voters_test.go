package adapter_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/diagnose"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func clusterWith(t *testing.T, fields string) []byte {
	t.Helper()
	return bytes.Replace(clusterFixture(t), []byte(`"status": {`), []byte(`"status": {`+fields+","), 1)
}

func TestCurrentVoterPool(t *testing.T) {
	t.Parallel()
	raw := clusterWith(t, `"readyReplicas":1, "voters":{"readyReplicas":3,"updatedReplicas":0},
 "openbao":{"initialized":true,"reportedLeader":"bao-1","version":"2.6.1","sealedReplicas":0},
 "operations":{"upgrade":{
 "active":{"strategy":"RollingUpdate","executionID":"run-2","fromVersion":"2.6.1","targetVersion":"2.6.2","stage":"UpdatingVoters"},
 "last":{"strategy":"BlueGreen","executionID":"run-1","fromVersion":"2.6.1","targetVersion":"2.6.4",
 "outcome":"RolledBack","reason":"PROVIDER_CANARY","startedAt":"2026-01-01T10:00:00Z","finishedAt":"2026-01-01T11:00:00Z"}}}`)
	c, err := adapter.ProjectCluster(nativeDocument(raw), nativeOptions())
	if err != nil {
		t.Fatal(err)
	}
	v := c.Voters
	if v == nil || *c.ReadyReplicas.Value != 3 || *v.UpdatedReplicas.Value != 0 || *v.SealedReplicas.Value != 0 || !*v.Initialized.Value ||
		v.ReportedLeader.Reported() != "bao-1" ||
		v.Version.Reported() != "2.6.1" ||
		c.ObservedVersion.Reported() != "2.7.0+ent" {
		t.Fatalf("voters, installed version = %+v, %+v", v, c.ObservedVersion)
	}
	if c.ActiveUpgrade == nil || c.LastUpgrade == nil || c.ActiveUpgrade.ExecutionID != "run-2" ||
		c.ActiveUpgrade.Stage != "UpdatingVoters" ||
		c.LastUpgrade.Outcome != "RolledBack" ||
		c.LastUpgrade.ExecutionID != "run-1" {
		t.Fatalf("upgrade = %+v, %+v", c.ActiveUpgrade, c.LastUpgrade)
	}
	last := *c.LastUpgrade
	if last.StartedAt == nil || last.FinishedAt == nil || !last.FinishedAt.After(*last.StartedAt) {
		t.Fatalf("timestamps: %+v", last)
	}
	last.StartedAt, last.FinishedAt = last.FinishedAt, last.StartedAt
	if last.Validate(false) == nil {
		t.Fatal("accepted reversed execution timestamps")
	}
	assertSafeReplay(t, c)
	for _, mutate := range []func(*evidence.UpgradeRecord){
		func(u *evidence.UpgradeRecord) { u.ExecutionID = "provider message" },
		func(u *evidence.UpgradeRecord) { u.Stage = "AwaitingPromotion" },
		func(u *evidence.UpgradeRecord) { u.Outcome = "Succeeded" },
		func(u *evidence.UpgradeRecord) { u.TargetVersion = "not-a-version" },
	} {
		copy := *c.ActiveUpgrade
		mutate(&copy)
		if copy.Validate(true) == nil {
			t.Fatalf("accepted invalid active attempt: %+v", copy)
		}
	}
	legacy, err := adapter.ProjectCluster(raw, projectionOptions())
	if err != nil || legacy.Voters != nil || legacy.ActiveUpgrade != nil || legacy.LastUpgrade != nil || *legacy.ReadyReplicas.Value != 1 {
		t.Fatalf("native facts on legacy contract: %v", err)
	}
}

func TestReadinessReferencesSelectedCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, want string
	}{
		{`"readyReplicas":1`, "status.readyReplicas"},
		{`"readyReplicas":3,"voters":{"readyReplicas":1}`, "status.voters.readyReplicas"},
	} {
		c, err := adapter.ProjectCluster(nativeDocument(clusterWith(t, tc.status)), nativeOptions())
		if err != nil {
			t.Fatal(err)
		}
		id, at := c.Reference.Identity, *c.Reference.CollectedAt.Value
		policy := diagnose.DefaultPolicy(at)
		policy.Rules = []diagnose.RuleID{diagnose.RuleReadiness}
		input := diagnose.ClusterInput{Subject: id, Observation: &c, Collection: evidence.Collection{
			Scope: evidence.Scope{
				Origin:    id.Origin,
				Group:     id.Group,
				Version:   "v1alpha1",
				Resource:  "openbaoclusters",
				Namespace: id.Namespace,
				Name:      id.Name,
				Action:    evidence.ReadGet,
			},
			Outcome:  evidence.CollectionComplete,
			Items:    1,
			Interval: evidence.Interval{StartedAt: at, CompletedAt: at},
		}}
		report, err := diagnose.Analyze(diagnose.Capture{Clusters: []diagnose.ClusterInput{input}}, policy)
		if err != nil || len(report.Findings) != 1 || report.Findings[0].Severity != diagnose.SeverityWarning {
			t.Fatalf("%s: findings=%v, error=%v", tc.want, report.Findings, err)
		}
		var fields []string
		for _, ref := range report.Findings[0].References {
			fields = append(fields, ref.Field)
		}
		if !slices.Equal(fields, []string{"metadata.generation", "spec.replicas", "status.observedGeneration", tc.want}) {
			t.Fatalf("readiness count from %s, references %v", tc.want, fields)
		}
	}
}

func TestAbsentAndMalformedStatusAreNotZero(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fields string
		state  evidence.ValueState
	}{
		{`"voters":{}`, evidence.ValueUnknown},
		{`"voters":null`, evidence.ValueInvalid},
		{`"voters":{"readyReplicas":-1}`, evidence.ValueInvalid},
		{`"voters":{"readyReplicas":0}`, evidence.ValueReported},
		{`"openbao":{"initialized":false}, "readyReplicas":2`, evidence.ValueUnknown},
	} {
		c, err := adapter.ProjectCluster(nativeDocument(clusterWith(t, tc.fields)), nativeOptions())
		if err != nil || c.Voters == nil || c.ReadyReplicas.State != tc.state ||
			(c.ReadyReplicas.Value != nil) != (tc.state == evidence.ValueReported) {
			t.Fatalf("%s: ready = %+v, %v", tc.fields, c.ReadyReplicas, err)
		}
	}
}

func TestUpgradeSummaryReplay(t *testing.T) {
	t.Parallel()
	c, err := adapter.ProjectCluster(
		nativeDocument(
			clusterWith(
				t,
				`"operations":{"upgrade":{"active":{"executionID":"abc","stage":"PROVIDER_CANARY"},"last":{"outcome":"Succeeded"}}}`,
			),
		),
		nativeOptions(),
	)
	if err != nil || c.ActiveUpgrade == nil || c.ActiveUpgrade.State != evidence.ObjectInvalid || c.LastUpgrade == nil ||
		c.LastUpgrade.State != evidence.ObjectInvalid {
		t.Fatalf("invalid upgrade state: %+v, %v", c.ActiveUpgrade, err)
	}
	raw, err := json.Marshal(c)
	if err != nil || bytes.Contains(raw, []byte("CANARY")) {
		t.Fatalf("unsafe projection: %v", err)
	}
	c.LastUpgrade.Outcome = "Succeeded"
	if c.Validate() == nil {
		t.Fatal("accepted a result without an execution")
	}
}

func TestConflictingAttemptsDoNotHideVoterFacts(t *testing.T) {
	t.Parallel()
	raw := clusterWith(t, `"voters":{"readyReplicas":2},
 "operations":{"upgrade":{
 "active":{"strategy":"RollingUpdate","executionID":"run","fromVersion":"2.6.1","targetVersion":"2.6.2","stage":"UpdatingVoters"},
 "last":{"strategy":"RollingUpdate","executionID":"run","fromVersion":"2.6.1","targetVersion":"2.6.2","outcome":"Succeeded"}}}`)
	c, err := adapter.ProjectCluster(nativeDocument(raw), nativeOptions())
	if err != nil || c.ReadyReplicas.Value == nil || *c.ReadyReplicas.Value != 2 || c.ActiveUpgrade == nil || c.LastUpgrade == nil ||
		c.ActiveUpgrade.State != evidence.ObjectInvalid || c.LastUpgrade.State != evidence.ObjectInvalid {
		t.Fatalf("conflicting executions=%+v/%+v ready=%+v err=%v", c.ActiveUpgrade, c.LastUpgrade, c.ReadyReplicas, err)
	}
}

func TestRejectUpgradeRecordsWithIncompatibleFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ which, fields string }{
		{"active", `"stage":"UpdatingVoters","outcome":123`},
		{"active", `"stage":"UpdatingVoters","outcome":null`},
		{"active", `"stage":"UpdatingVoters","finishedAt":"2026-01-01T10:00:00Z"`},
		{"last", `"outcome":"Succeeded","stage":false`},
		{"last", `"outcome":"RolledBack"`},
	} {
		raw := clusterWith(t, `"operations":{"upgrade":{"`+tc.which+`":{
  "executionID":"run-2","strategy":"RollingUpdate","fromVersion":"2.6.1","targetVersion":"2.6.2",`+tc.fields+`}}}`)
		c, err := adapter.ProjectCluster(nativeDocument(raw), nativeOptions())
		record := c.ActiveUpgrade
		if tc.which == "last" {
			record = c.LastUpgrade
		}
		if err != nil || record == nil || *record != (evidence.UpgradeRecord{State: evidence.ObjectInvalid}) {
			t.Errorf("wrong projection for %s %s: %+v, %v", tc.which, tc.fields, record, err)
		}
	}
}
