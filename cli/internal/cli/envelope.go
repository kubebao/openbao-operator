package cli

import (
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// These fields belong to the process result. Never add them to a saved request
// or a bundle. Existing status, diagnosis and control reports keep their facts.
type resultInfo struct {
	Command         string   `json:"command"`
	Reason          string   `json:"reason"`
	MissingEvidence []string `json:"missingEvidence"`
}

type reportSummary struct {
	resultInfo
	Findings []doctor.Finding `json:"findings"`
}

type reportInterval struct {
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
}

// reportTarget extends the process result without changing the saved bundle target.
type reportTarget struct {
	evidence.Target
	Kind string `json:"kind,omitempty"`
}

type reportScope struct {
	reportInterval
	Target     reportTarget    `json:"target"`
	Collection []evidence.Step `json:"collection"`
}

type envelope struct {
	findingIDs    map[string]bool
	SchemaVersion string `json:"schemaVersion"`
	reportScope
	reportSummary
	ResultCode string `json:"resultCode"`
	ExitCode   int    `json:"exitCode"`
}

func commandName(command *cobra.Command) string {
	name := command.Name()
	for parent := command.Parent(); parent != nil && parent.HasParent(); parent = parent.Parent() {
		name = parent.Name() + " " + name
	}
	return "cluster " + name
}

func newEnvelope(command string, scope reportScope, result string) envelope {
	if scope.Collection == nil {
		scope.Collection = []evidence.Step{}
	}
	return envelope{
		SchemaVersion: "v1", reportScope: scope, reportSummary: summary(command, result, scope.Collection),
		ResultCode: result, ExitCode: collectionExitCode(result),
	}
}

func scopeFrom(snapshot evidence.Snapshot) reportScope {
	return reportScope{
		reportInterval: reportInterval{snapshot.StartedAt, snapshot.CompletedAt},
		Target:         reportTarget{Target: snapshot.Target}, Collection: snapshot.Collection,
	}
}

func summary(command, result string, collection []evidence.Step) reportSummary {
	info := resultInfo{Command: command, Reason: result, MissingEvidence: []string{}}
	for _, step := range collection {
		if step.Outcome == "collected" || step.Outcome == "not_applicable" && step.Action == "discover" {
			continue
		}
		reason := step.Resource + "_" + step.Outcome
		info.missing(reason)
		if info.Reason == "incomplete" {
			info.Reason = reason
		}
	}
	if result == "completed" {
		info.Reason = "collected"
	}
	if collectionExitCode(result) == 3 && len(info.MissingEvidence) == 0 {
		info.missing(result)
	}
	return reportSummary{resultInfo: info, Findings: []doctor.Finding{}}
}

func (r *resultInfo) missing(codes ...string) {
	for _, code := range codes {
		if code != "" && !slices.Contains(r.MissingEvidence, code) {
			r.MissingEvidence = append(r.MissingEvidence, code)
		}
	}
}

func (r *resultInfo) addCoverage(coverage []doctor.RuleCoverage) {
	for _, rule := range coverage {
		if rule.State == "insufficient_evidence" || rule.State == "not_requested" {
			r.missing(rule.MissingEvidence...)
			if len(rule.MissingEvidence) == 0 {
				r.missing(rule.RuleID + "_incomplete")
			}
		}
	}
}

func (r *envelope) incomplete(reason string) {
	r.ResultCode, r.Reason, r.ExitCode = "incomplete", reason, 3
	r.missing(reason)
}

func (r *envelope) applyThreshold(threshold string) {
	if r.ExitCode != 0 {
		return
	}
	for _, finding := range r.Findings {
		if findingFails(finding.Severity, threshold) {
			r.ResultCode, r.Reason, r.ExitCode = "findings", "threshold_reached", 2
			return
		}
	}
}
