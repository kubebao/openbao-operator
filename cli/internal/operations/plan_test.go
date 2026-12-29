package operations_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func controlCluster(t testing.TB, maintenance string) evidence.Cluster {
	t.Helper()
	raw := `{"apiVersion":"openbao.org/v1alpha1","kind":"OpenBaoCluster",` +
		`"metadata":{"namespace":"team","name":"bao","uid":"cluster-1","resourceVersion":"opaque-1","generation":7},` +
		`"spec":{"version":"2.7.2","replicas":3,"paused":false` + maintenance + `},"status":{"observedGeneration":7}}`
	cluster, err := adapter.ProjectCluster([]byte(raw), adapter.ProjectionOptions{
		Origin: "origin-1", Contract: adapter.OpenBaoV1Alpha1,
		CollectedAt: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC), Limits: adapter.DefaultProjectionLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

func pausePlan(t testing.TB) operations.Plan {
	t.Helper()
	plan, err := operations.PreparePause(controlCluster(t, ""), adapter.OpenBaoV1Alpha1, true)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestPrepareRejectsUnsafeEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*evidence.Cluster)
	}{
		{"unsupported-version", func(c *evidence.Cluster) { c.Reference.APIVersion = "openbao.org/v2" }},
		{"missing-version", func(c *evidence.Cluster) { c.Reference.ResourceVersion = evidence.Text{State: evidence.ValueUnknown} }},
		{"missing-generation", func(c *evidence.Cluster) { c.Generation = evidence.Integer{State: evidence.ValueUnknown} }},
		{"deleting", func(c *evidence.Cluster) {
			c.DeletionTimestamp = evidence.Timestamp{
				State: evidence.ValueReported,
				Value: new(c.Reference.CollectedAt.Value.Add(time.Hour)),
			}
		}},
		{"invalid-deletion", func(c *evidence.Cluster) { c.DeletionTimestamp = evidence.Timestamp{State: evidence.ValueInvalid} }},
		{"missing-deletion-state", func(c *evidence.Cluster) { c.DeletionTimestamp = evidence.Timestamp{} }},
		{"path-injection", func(c *evidence.Cluster) { c.Reference.Identity.Name = "bao/../../secrets" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := controlCluster(t, "")
			tc.mutate(&cluster)
			if _, err := operations.PreparePause(cluster, adapter.OpenBaoV1Alpha1, true); !errors.Is(err, operations.ErrInvalidPlan) {
				t.Fatalf("pause error = %v", err)
			}
			if _, err := operations.PrepareMaintenance(cluster, adapter.OpenBaoV1Alpha1, true); !errors.Is(err, operations.ErrInvalidPlan) {
				t.Fatalf("maintenance error = %v", err)
			}
		})
	}
}

func TestPlanReplayAndValidation(t *testing.T) {
	t.Parallel()
	original := pausePlan(t)
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var replay operations.Plan
	if err := json.Unmarshal(raw, &replay); err != nil || replay.Validate() != nil {
		t.Fatalf("valid plan replay failed: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*operations.Plan)
	}{
		{"control", func(p *operations.Plan) { p.Control = "delete" }},
		{"group", func(p *operations.Plan) { p.Target.Identity.Group = "other.example" }},
		{"version", func(p *operations.Plan) { p.Target.APIVersion = "openbao.org/v2" }},
		{"field", func(p *operations.Plan) { p.Target.Field = "spec.paused" }},
		{"kind", func(p *operations.Plan) { p.Target.Identity.Kind = "Secret" }},
		{"namespace", func(p *operations.Plan) { p.Target.Identity.Namespace = "team?dryRun=All" }},
		{"name", func(p *operations.Plan) { p.Target.Identity.Name = "bao%2fsecrets" }},
		{"empty-resource-version", func(p *operations.Plan) { p.Target.ResourceVersion.Value = new(string) }},
		{"implied-resource-version", func(p *operations.Plan) { p.Target.ResourceVersion.State = evidence.ValueImplied }},
		{"zero-generation", func(p *operations.Plan) { p.Generation.Value = new(int64) }},
		{"implied-generation", func(p *operations.Plan) { p.Generation.State = evidence.ValueImplied }},
		{"pause-ancestor", func(p *operations.Plan) { p.MaintenanceState = evidence.ObjectReported }},
		{"maintenance-ancestor", func(p *operations.Plan) { p.Control = operations.ControlMaintenance }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var plan operations.Plan
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&plan)
			if !errors.Is(plan.Validate(), operations.ErrInvalidPlan) {
				t.Fatal("tampered plan is valid")
			}
		})
	}
}

func TestPrepareRejectsInvalidControlFields(t *testing.T) {
	t.Parallel()
	cluster := controlCluster(t, `,"maintenance":{"enabled":false}`)
	cluster.Paused = evidence.Boolean{State: evidence.ValueInvalid}
	if _, err := operations.PreparePause(cluster, adapter.OpenBaoV1Alpha1, true); !errors.Is(err, operations.ErrInvalidPlan) {
		t.Fatalf("invalid pause field error = %v", err)
	}
	cluster = controlCluster(t, `,"maintenance":{"enabled":false}`)
	cluster.Maintenance.Enabled = evidence.Boolean{State: evidence.ValueInvalid}
	if _, err := operations.PrepareMaintenance(cluster, adapter.OpenBaoV1Alpha1, true); !errors.Is(err, operations.ErrInvalidPlan) {
		t.Fatalf("invalid maintenance field error = %v", err)
	}
}

func TestPlanCopiesPreconditionsAndPreservesPausedIntent(t *testing.T) {
	t.Parallel()
	cluster := controlCluster(t, "")
	*cluster.Paused.Value = true
	plan, err := operations.PrepareMaintenance(cluster, adapter.OpenBaoV1Alpha1, true)
	if err != nil {
		t.Fatal(err)
	}
	*cluster.Reference.ResourceVersion.Value = "changed"
	*cluster.Generation.Value = 99
	*cluster.Reference.CollectedAt.Value = time.Time{}
	if plan.Validate() != nil || *plan.Target.ResourceVersion.Value != "opaque-1" || *plan.Generation.Value != 7 ||
		plan.Control != operations.ControlMaintenance || !plan.Enabled {
		t.Fatalf("plan lost preconditions or changed intent: %+v", plan)
	}
}
