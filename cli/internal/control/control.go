// Package control submits guarded requests and waits for separately collected evidence.
package control

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	shared "github.com/kubebao/openbao-operator/client/evidence"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

type Options struct {
	Restart        bool
	Control        operations.Control
	Enabled        bool
	DryRun         bool
	Submit         bool
	Wait           bool
	WaitTimeout    time.Duration
	PollInterval   time.Duration
	RequestTimeout time.Duration
	RequestFile    string
	// Observe receives each assessment that is still pending during a wait. It must not block.
	Observe func(operations.Assessment)
}

// Report separates API acceptance from observation. Read-only observation has no Submission.
type Report struct {
	ReadOnly         bool                         `json:"readOnly,omitempty"`
	RequestFile      string                       `json:"-"`
	SchemaVersion    string                       `json:"schemaVersion"`
	Target           evidence.Target              `json:"target"`
	ResultCode       string                       `json:"resultCode"`
	ExitCode         int                          `json:"exitCode"`
	Request          Request                      `json:"-"`
	Strategy         *RestartStrategy             `json:"strategy,omitempty"`
	Blockers         []operations.RestartBlocker  `json:"blockers,omitempty"`
	Submission       *Result                      `json:"submission,omitempty"`
	Assessment       *operations.Assessment       `json:"assessment,omitempty"`
	AssessmentPolicy *operations.AssessmentPolicy `json:"assessmentPolicy,omitempty"`
	Collection       []evidence.Step              `json:"collection"`
	Warnings         []string                     `json:"warnings,omitzero"`
}

// Run submits at most once. A wait never retries a mutation, including after an unknown outcome.
func Run(ctx context.Context, client *collect.ControlClient, options Options) Report {
	snapshot := client.Collect(ctx)
	report := Report{
		SchemaVersion: "v1", Target: snapshot.Target, ResultCode: snapshot.ResultCode,
		Collection: snapshot.Collection,
	}
	if !options.Restart {
		report.Warnings = []string{}
	}
	cluster, ok := observed(snapshot)
	if !ok {
		report.ExitCode = 3
		if snapshot.ResultCode == "not_found" || snapshot.ResultCode == "ambiguous_api_group" {
			report.ExitCode = 1
		}
		return report
	}
	if !report.prepare(cluster, client.Contract(), options) {
		report.ExitCode = 3
		return report
	}
	report.Submission, report.ResultCode, report.ExitCode = dispatch(ctx, client, options, report.Request)
	if report.Submission != nil {
		report.RequestFile = options.RequestFile
	}
	if options.Wait && report.Submission.canObserve() {
		report.observe(ctx, client.Client, options)
	}
	return report
}

func (r *Report) prepare(c shared.Cluster, contract adapter.Contract, options Options) bool {
	r.Request.FormatVersion = requestVersion
	if options.Restart {
		if options.Control != "" || options.Enabled {
			r.ResultCode = "invalid_restart_evidence"
			return false
		}
		p, err := operations.PrepareRestart(c, contract, time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			r.ResultCode = "invalid_restart_evidence"
			if errors.Is(err, operations.ErrRestartBlocked) {
				r.ResultCode = "restart_blocked"
				r.restrictions(c)
			}
			return false
		}
		r.Request.Restart = &p
		return true
	}
	plan, err := prepare(c, contract, options)
	if err != nil {
		r.ResultCode = "invalid_control_evidence"
		return false
	}
	r.Request.Control = &plan
	if options.Control == operations.ControlMaintenance && c.Paused.Value != nil && *c.Paused.Value {
		r.Warnings = append(r.Warnings, "maintenance_propagation_blocked_paused")
	}
	return true
}

func prepare(cluster shared.Cluster, contract adapter.Contract, options Options) (operations.Plan, error) {
	switch options.Control {
	case operations.ControlMaintenance:
		return operations.PrepareMaintenance(cluster, contract, options.Enabled)
	case operations.ControlPause:
		return operations.PreparePause(cluster, contract, options.Enabled)
	default:
		return operations.Plan{}, operations.ErrInvalidPlan
	}
}

func observed(snapshot collect.ClusterRead) (shared.Cluster, bool) {
	cluster := snapshot.Cluster
	if snapshot.ResultCode != "completed" || cluster == nil {
		return shared.Cluster{}, false
	}
	return *cluster, true
}

// RestartStrategy preserves absence separately from the reported value.
// It describes restrictions only and is never part of a saved restart plan.
type RestartStrategy struct {
	Requested shared.Text `json:"requested"`
	Accepted  shared.Text `json:"accepted"`
}

func (r *Report) restrictions(cluster shared.Cluster) {
	r.Blockers = operations.RestartBlockers(cluster)
	r.Strategy = &RestartStrategy{Requested: cluster.UpgradeStrategy, Accepted: cluster.AcceptedUpgradeStrategy}
}

// Summary omits the redundant restart restriction only when the observed
// generation is the sole blocker. The underlying assessment remains intact.
func (r Report) Summary() (*operations.Assessment, []operations.RestartBlocker) {
	a := r.Assessment
	if a == nil || a.State != operations.AssessmentInsufficient ||
		len(r.Blockers) != 1 || r.Blockers[0] != operations.RestartGenerationUnconfirmed ||
		!slices.Contains(a.Reasons, operations.ReasonGeneration) {
		return a, r.Blockers
	}
	summary := *a
	summary.Reasons = slices.DeleteFunc(slices.Clone(a.Reasons), func(reason operations.AssessmentReason) bool {
		return reason == operations.ReasonRestartBlocked
	})
	return &summary, nil
}
