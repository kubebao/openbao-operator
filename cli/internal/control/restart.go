package control

import (
	"context"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"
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
	Assessment       *operations.Assessment       `json:"assessment,omitempty"`
	AssessmentPolicy *operations.AssessmentPolicy `json:"assessmentPolicy,omitempty"`
	Collection       []evidence.Step              `json:"collection"`
}

func (r *RestartReport) restrictions(cluster shared.Cluster) {
	r.Blockers = operations.RestartBlockers(cluster)
	r.Strategy = &RestartStrategy{Requested: cluster.UpgradeStrategy, Accepted: cluster.AcceptedUpgradeStrategy}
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
		if assessment.State == operations.AssessmentBlocked {
			report.restrictions(cluster)
			report.ResultCode, report.ExitCode = "observation_blocked", 3
			return report
		}
		if !options.Wait || stopObservation(report.Collection) {
			report.ResultCode, report.ExitCode = "observation_incomplete", 3
			return report
		}
		if options.Observe != nil {
			options.Observe(assessment)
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
