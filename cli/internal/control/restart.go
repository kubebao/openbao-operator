package control

import (
	"context"
	"errors"
	"slices"
	"time"

	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// RestartStrategy preserves absence separately from the reported value.
// It describes restrictions only and is never part of a saved restart plan.
type RestartStrategy struct {
	Requested shared.Text `json:"requested"`
	Accepted  shared.Text `json:"accepted"`
}

// RestartReport separates a restart request from later rollout observations.
// An observed rollout does not attribute Pod replacement to this request.
type RestartReport struct {
	Strategy         *RestartStrategy             `json:"strategy,omitempty"`
	Blockers         []operations.RestartBlocker  `json:"blockers,omitempty"`
	ReadOnly         bool                         `json:"readOnly,omitempty"`
	RequestFile      string                       `json:"-"`
	SchemaVersion    string                       `json:"schemaVersion"`
	Target           evidence.Target              `json:"target"`
	ResultCode       string                       `json:"resultCode"`
	ExitCode         int                          `json:"exitCode"`
	Plan             *operations.RestartPlan      `json:"plan,omitempty"`
	Submission       *Result                      `json:"submission,omitempty"`
	Assessment       *operations.Assessment       `json:"assessment,omitempty"`
	AssessmentPolicy *operations.AssessmentPolicy `json:"assessmentPolicy,omitempty"`
	Collection       []evidence.Step              `json:"collection"`
}

// RunRestart submits one marker once. Waiting only reads the selected group and UID.
func RunRestart(ctx context.Context, client *collect.ControlClient, options Options) RestartReport {
	snapshot := client.Collect(ctx)
	report := RestartReport{
		SchemaVersion: "v1", Target: snapshot.Target, ResultCode: snapshot.ResultCode, Collection: snapshot.Collection,
	}
	cluster, ok := observed(snapshot)
	if !ok {
		report.ExitCode = 3
		if snapshot.ResultCode == "not_found" || snapshot.ResultCode == "ambiguous_api_group" {
			report.ExitCode = 1
		}
		return report
	}
	marker := time.Now().UTC().Format(time.RFC3339Nano)
	plan, err := operations.PrepareRestart(cluster, client.Contract(), marker)
	if err != nil {
		report.ResultCode, report.ExitCode = "invalid_restart_evidence", 3
		if errors.Is(err, operations.ErrRestartBlocked) {
			report.ResultCode = "restart_blocked"
			report.restrictions(cluster)
		}
		return report
	}
	report.Plan = &plan
	request := Request{FormatVersion: requestVersion, Restart: &plan}
	report.Submission, report.ResultCode, report.ExitCode = dispatch(ctx, client, options, request)
	if report.Submission != nil {
		report.RequestFile = options.RequestFile
	}
	if !options.Wait || !report.Submission.canObserve() {
		return report
	}
	return waitRestart(ctx, client.Client, options, report)
}

func (r *RestartReport) restrictions(cluster shared.Cluster) {
	r.Blockers = operations.RestartBlockers(cluster)
	r.Strategy = &RestartStrategy{Requested: cluster.UpgradeStrategy, Accepted: cluster.AcceptedUpgradeStrategy}
}

// Summary omits the redundant restart restriction only when the observed
// generation is the sole blocker. The underlying assessment remains intact.
func (r RestartReport) Summary() (*operations.Assessment, []operations.RestartBlocker) {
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

func waitRestart(ctx context.Context, client *collect.Client, options Options, report RestartReport) RestartReport {
	ctx, cancel := context.WithTimeout(ctx, options.WaitTimeout)
	defer cancel()
	for {
		if ctx.Err() != nil {
			report.ResultCode, report.ExitCode = "wait_incomplete", 3
			return report
		}
		report.Assessment, report.AssessmentPolicy, report.Blockers, report.Strategy = nil, nil, nil, nil
		snapshot := client.Collect(ctx)
		report.Target, report.Collection = snapshot.Target, snapshot.Collection
		cluster, ok := observed(snapshot)
		if !ok {
			report.ResultCode, report.ExitCode = snapshot.ResultCode, 3
			return report
		}
		related, err := client.ControlWorkloads(ctx, cluster)
		if err != nil {
			report.ResultCode, report.ExitCode = "assessment_incomplete", 3
			return report
		}
		report.Collection = append(report.Collection, collect.RelatedSteps(related)...)
		policy := operations.DefaultAssessmentPolicy(time.Now().UTC())
		assessment, err := operations.AssessRestart(*report.Plan, cluster, related, policy)
		if err != nil {
			report.ResultCode, report.ExitCode = "assessment_incomplete", 3
			return report
		}
		report.Assessment, report.AssessmentPolicy = &assessment, &policy
		if assessment.State == operations.AssessmentObserved {
			report.ResultCode, report.ExitCode = "observed", 0
			return report
		}
		if assessment.State == operations.AssessmentBlocked || slices.Contains(assessment.Reasons, operations.ReasonRestartBlocked) {
			report.restrictions(cluster)
		}
		if assessment.State == operations.AssessmentBlocked {
			report.ResultCode, report.ExitCode = "observation_blocked", 3
			return report
		}
		if !options.Wait || stopObservation(report.Collection) {
			report.ResultCode, report.ExitCode = "observation_incomplete", 3
			return report
		}
		if options.Observe != nil {
			summary, _ := report.Summary()
			options.Observe(*summary)
		}
		timer := time.NewTimer(options.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			report.ResultCode, report.ExitCode = "wait_incomplete", 3
			return report
		case <-timer.C:
		}
	}
}
