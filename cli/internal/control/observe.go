package control

import (
	"context"
	"slices"
	"time"

	shared "github.com/kubebao/openbao-operator/client/evidence"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/operations"
)

// Observe assesses the original plan with reads only. It never prepares or submits a new request.
func Observe(ctx context.Context, client *collect.Client, request Request, options Options) Report {
	report := Report{
		SchemaVersion: "v1", ReadOnly: true, Request: request, RequestFile: options.RequestFile,
		Target: client.Target(), Collection: []evidence.Step{},
	}
	if request.Validate() != nil || client.BindTarget(request.Target()) != nil {
		report.ResultCode, report.ExitCode = "invalid_request_target", 1
		return report
	}
	if request.Control != nil {
		report.Warnings = []string{}
	}
	report.Target = client.Target()
	report.observe(ctx, client, options)
	return report
}

// Each sample replaces the previous assessment. A failed read cannot leave a
// stale assessment or an old restart blocker in the result.
func (r *Report) observe(ctx context.Context, client *collect.Client, options Options) {
	ctx, cancel := context.WithTimeout(ctx, options.WaitTimeout)
	defer cancel()
	r.ExitCode = 3
	for ctx.Err() == nil {
		r.Assessment, r.AssessmentPolicy, r.Blockers, r.Strategy = nil, nil, nil, nil
		snapshot := client.Collect(ctx)
		r.Target, r.Collection = snapshot.Target, snapshot.Collection
		cluster, ok := observed(snapshot)
		if !ok {
			r.ResultCode = snapshot.ResultCode
			return
		}
		if err := r.assess(ctx, client, cluster); err != nil {
			r.ResultCode = "assessment_incomplete"
			return
		}
		switch r.Assessment.State {
		case operations.AssessmentObserved:
			r.ResultCode, r.ExitCode = "observed", 0
			return
		case operations.AssessmentBlocked:
			r.ResultCode = "observation_blocked"
			return
		case operations.AssessmentPending, operations.AssessmentInsufficient:
		}
		if !options.Wait || stopObservation(r.Collection) {
			r.ResultCode = "observation_incomplete"
			return
		}
		if options.Observe != nil {
			sample, _ := r.Summary()
			options.Observe(*sample)
		}
		select {
		case <-ctx.Done():
		case <-time.After(options.PollInterval):
		}
	}
	r.ResultCode = "wait_incomplete"
}

func (r *Report) assess(ctx context.Context, client *collect.Client, c shared.Cluster) error {
	var assessment operations.Assessment
	var policy operations.AssessmentPolicy
	var err error
	if p := r.Request.Control; p != nil && p.Control == operations.ControlPause {
		policy = operations.DefaultAssessmentPolicy(time.Now().UTC())
		assessment, err = operations.AssessPause(*p, c, policy)
	} else {
		related, readErr := client.ControlWorkloads(ctx, c)
		if readErr != nil {
			return readErr
		}
		r.Collection = append(r.Collection, collect.RelatedSteps(related)...)
		policy = operations.DefaultAssessmentPolicy(time.Now().UTC())
		if restart := r.Request.Restart; restart != nil {
			assessment, err = operations.AssessRestart(*restart, c, related, policy)
			if err == nil &&
				(assessment.State == operations.AssessmentBlocked || slices.Contains(assessment.Reasons, operations.ReasonRestartBlocked)) {
				r.restrictions(c)
			}
		} else {
			assessment, err = operations.AssessMaintenance(*r.Request.Control, c, related, policy)
		}
	}
	if err == nil {
		r.Assessment, r.AssessmentPolicy = &assessment, &policy
	}
	return err
}

// An inaccessible scope or a replaced object cannot become valid by polling
// the same request. Retain the assessment and stop without another read.
func stopObservation(collection []evidence.Step) bool {
	for _, step := range collection {
		switch step.Outcome {
		case "denied", "not_found", "not_applicable", "replaced", "invalid":
			return true
		}
	}
	return false
}
