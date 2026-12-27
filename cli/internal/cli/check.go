package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"

	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/diagnose"
)

type checkOptions struct {
	displayOptions
	requirement string
	allowed     []string
	wait        bool
	timeout     time.Duration
	interval    time.Duration
}

func (o *checkOptions) addFlags(command *cobra.Command, requirements ...diagnose.Requirement) {
	o.displayOptions.addFlags(command)
	for _, requirement := range requirements {
		o.allowed = append(o.allowed, string(requirement))
	}
	flags := command.Flags()
	kit.StringOnce(command, &o.requirement, "require", "", "Required assertion", o.allowed...)
	flags.BoolVar(&o.wait, "wait", false, "Wait for the selected revision. Stop on a changed target or a failed read")
	flags.DurationVar(&o.timeout, "wait-timeout", defaultWaitTimeout, "Maximum time to observe the selected revision")
	addPollInterval(command, &o.interval)
}

func (o checkOptions) validate(command *cobra.Command) error {
	if !slices.Contains(o.allowed, o.requirement) {
		return errors.New("--require must be " + strings.Join(o.allowed, " or "))
	}
	if o.timeout <= 0 || o.interval < minPollInterval {
		return errors.New("wait timeout must be positive and poll interval must be at least 100ms")
	}
	if !o.wait && (command.Flags().Changed("wait-timeout") || command.Flags().Changed("poll-interval")) {
		return errors.New("--wait-timeout and --poll-interval require --wait")
	}
	return nil
}

// selectedRevision is fixed by the first sample. Never infer identity from a
// display name, an abbreviated digest or the state of a later revision.
type selectedRevision struct {
	UID            string `json:"uid,omitempty"`
	Generation     *int64 `json:"generation,omitempty"`
	SnapshotDigest string `json:"snapshotDigest,omitempty"`
}

func (s selectedRevision) changed(next selectedRevision) string {
	switch {
	case s.UID != next.UID:
		return "resource_replaced"
	case s.Generation == nil || next.Generation == nil:
		return "generation_unconfirmed"
	case *s.Generation != *next.Generation:
		return "generation_changed"
	case s.SnapshotDigest != next.SnapshotDigest:
		return "snapshot_digest_changed"
	default:
		return ""
	}
}

type checkReport struct {
	envelope
	Requirement        diagnose.Requirement        `json:"requirement"`
	Selected           selectedRevision            `json:"selected"`
	Attempts           int                         `json:"attempts"`
	WaitResult         string                      `json:"waitResult,omitempty"`
	SnapshotComparison diagnose.SnapshotComparison `json:"snapshotComparison,omitempty"`
	Observation        *evidence.Observation       `json:"observation,omitempty"`
	evaluated          bool
	retryable          bool
}

func (r *envelope) addFindings(findings []diagnose.Finding) {
	for _, f := range findings {
		projected, err := doctor.ProjectFinding(f, nil)
		if err != nil {
			r.incomplete("finding_invalid")
			continue
		}
		if r.findingIDs == nil {
			r.findingIDs = make(map[string]bool)
		}
		if !r.findingIDs[projected.ID] {
			r.findingIDs[projected.ID] = true
			r.Findings = append(r.Findings, projected)
		}
	}
}

func (r *checkReport) assess(result diagnose.RequirementResult) {
	r.evaluated = true
	r.SnapshotComparison = result.SnapshotComparison
	r.missing(result.Missing...)
	r.ResultCode, r.Reason = string(result.State), result.Reason
	switch result.State {
	case diagnose.Satisfied:
		r.ExitCode = 0
	case diagnose.Unmet:
		r.ExitCode = 2
	case diagnose.Incomplete:
		r.ExitCode = 3
	default:
		r.incomplete("unsupported_result")
	}
	r.addFindings(result.Findings)
	r.retryable = result.Retryable && r.ExitCode != 0 && r.Reason == result.Reason
}

// run emits only the final evaluation. The client pins UIDs on the wire.
// Revision checks also run before a later result can satisfy the requirement.
func (o checkOptions) run(command *cobra.Command, term *terminal, sample func(context.Context) checkReport) error {
	ctx := command.Context()
	var progress *render.Progress
	if o.wait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
		if out := term.stderr(); o.output == "text" && out.Terminal() && out.Styled() {
			progress = render.NewProgress(out)
		}
	}
	report := o.evaluate(ctx, progress, sample)
	progress.Clear()
	out := term.stdout(command)
	var err error
	if o.output == "json" {
		err = writeJSON(out.Unstyled(), report)
	} else {
		err = writeCheckText(out, report, o.verbose)
	}
	if err != nil {
		return err
	}
	return term.delivered(reportResult("check", report.Reason, report.ExitCode))
}

func (o checkOptions) evaluate(ctx context.Context, progress *render.Progress, sample func(context.Context) checkReport) checkReport {
	var selected selectedRevision
	for attempt := 1; ; attempt++ {
		r := sample(ctx)
		r.Attempts = attempt
		if !o.wait {
			return r
		}
		if attempt == 1 {
			selected = r.Selected
		} else {
			if reason := selected.changed(r.Selected); reason != "" && r.evaluated {
				r.incomplete(reason)
				r.retryable = false
			}
			r.Selected = selected
		}
		if ctx.Err() != nil {
			return stoppedCheck(ctx, r)
		}
		if r.retryable && (selected.Generation == nil || selected.UID == "") {
			r.incomplete("generation_unconfirmed")
			r.retryable = false
		}
		if !r.retryable {
			r.WaitResult = "stopped"
			if r.ExitCode == 0 {
				r.WaitResult = "satisfied"
			}
			return r
		}
		progress.Update(fmt.Sprintf("Waiting for %s · %s", r.Requirement, render.Humanize(r.Reason)))
		if !nextSample(ctx, o.interval) {
			return stoppedCheck(ctx, r)
		}
	}
}

func stoppedCheck(ctx context.Context, r checkReport) checkReport {
	r.WaitResult = "timeout"
	if errors.Is(ctx.Err(), context.Canceled) {
		r.WaitResult = "interrupted"
		r.incomplete("interrupted")
	} else if r.ExitCode == 0 {
		r.incomplete("wait_timeout")
	}
	return r
}
