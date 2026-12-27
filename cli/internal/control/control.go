// Package control verifies saved requests against later observations.
package control

import (
	"context"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"
)

type Options struct {
	Control      operations.Control
	Enabled      bool
	Wait         bool
	WaitTimeout  time.Duration
	PollInterval time.Duration
	RequestFile  string
	// Observe receives each assessment that is still pending during a wait. It must not block.
	Observe func(operations.Assessment)
}

// Report describes the evidence collected for a saved request.
type Report struct {
	ReadOnly         bool                         `json:"readOnly,omitempty"`
	RequestFile      string                       `json:"-"`
	SchemaVersion    string                       `json:"schemaVersion"`
	Target           evidence.Target              `json:"target"`
	ResultCode       string                       `json:"resultCode"`
	ExitCode         int                          `json:"exitCode"`
	Plan             *operations.Plan             `json:"plan,omitempty"`
	Assessment       *operations.Assessment       `json:"assessment,omitempty"`
	AssessmentPolicy *operations.AssessmentPolicy `json:"assessmentPolicy,omitempty"`
	Collection       []evidence.Step              `json:"collection"`
	Warnings         []string                     `json:"warnings"`
}

func observed(snapshot evidence.Snapshot) (shared.Cluster, bool) {
	if snapshot.ResultCode != "completed" || snapshot.NormalizedEvidence == nil || len(snapshot.NormalizedEvidence.Clusters) != 1 ||
		snapshot.NormalizedEvidence.Clusters[0].Observation == nil {
		return shared.Cluster{}, false
	}
	return *snapshot.NormalizedEvidence.Clusters[0].Observation, true
}

func wait(ctx context.Context, client *collect.Client, options Options, report Report) Report {
	ctx, cancel := context.WithTimeout(ctx, options.WaitTimeout)
	defer cancel()
	for {
		if ctx.Err() != nil {
			report.ResultCode, report.ExitCode = "wait_incomplete", 3
			return report
		}
		report.Assessment, report.AssessmentPolicy = nil, nil
		snapshot := client.Collect(ctx)
		report.Target, report.Collection = snapshot.Target, snapshot.Collection
		cluster, ok := observed(snapshot)
		if !ok {
			report.ResultCode, report.ExitCode = snapshot.ResultCode, 3
			return report
		}
		var assessment operations.Assessment
		var err error
		policy := operations.DefaultAssessmentPolicy(time.Now().UTC())
		if options.Control == operations.ControlMaintenance {
			related, readErr := client.ControlWorkloads(ctx, cluster)
			if readErr != nil {
				report.ResultCode, report.ExitCode = "assessment_incomplete", 3
				return report
			}
			report.Collection = append(report.Collection, collect.RelatedSteps(related)...)
			policy = operations.DefaultAssessmentPolicy(time.Now().UTC())
			assessment, err = operations.AssessMaintenance(*report.Plan, cluster, related, policy)
		} else {
			assessment, err = operations.AssessPause(*report.Plan, cluster, policy)
		}
		if err != nil {
			report.ResultCode, report.ExitCode = "assessment_incomplete", 3
			return report
		}
		report.Assessment = &assessment
		report.AssessmentPolicy = &policy
		if assessment.State == operations.AssessmentObserved {
			report.ResultCode, report.ExitCode = "observed", 0
			return report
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
