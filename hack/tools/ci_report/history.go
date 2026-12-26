package main

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// History is an offline observation window. It has no credentials, publication
// path or authority to infer which checks a branch requires.
type history[T any] struct {
	Version int        `json:"version"`
	Merges  []merge[T] `json:"merges"`
}

type check struct {
	Name        string     `json:"name"`
	Conclusion  string     `json:"conclusion"`
	CompletedAt *time.Time `json:"completedAt"`
}

type milestones struct {
	PR                int        `json:"pr"`
	MergeSHA          string     `json:"mergeSHA"`
	OpenedAt          *time.Time `json:"openedAt"`
	ReviewRequestedAt *time.Time `json:"reviewRequestedAt"`
	ReviewedAt        *time.Time `json:"reviewedAt"`
	QueuedAt          *time.Time `json:"queuedAt"`
	DecisionAt        *time.Time `json:"decisionAt"`
	MergedAt          *time.Time `json:"mergedAt"`
	Checks            []check    `json:"checks"`
}

type merge[T any] struct {
	milestones
	Attempts    []T      `json:"attempts"`
	Review      *float64 `json:"reviewSeconds"`
	Queue       *float64 `json:"queueToMergeSeconds"`
	Integration *float64 `json:"decisionToMergeSeconds"`
	Rebuilds    int      `json:"observedGroupRebuilds"`
}

func reportHistory(path, jsonPath, markdownPath string) error {
	var input history[attemptInput]
	if err := readJSON(path, &input); err != nil {
		return err
	}
	report, err := collect(input)
	if err != nil {
		return err
	}
	return writeReport(jsonPath, markdownPath, report, historyMarkdown(report))
}

func collect(input history[attemptInput]) (history[attemptRecord], error) {
	report := history[attemptRecord]{Version: 1}
	if input.Version != 1 || len(input.Merges) == 0 {
		return report, errors.New("expected version 1 history with merges")
	}
	// A group shared across PRs must be supplied once for the whole window.
	seenRuns := map[int64]attemptInput{}
	seenJobs := map[int64]bool{}
	prs := map[int]bool{}
	for _, m := range input.Merges {
		if m.PR < 1 || prs[m.PR] {
			return report, errors.New("missing or duplicate pull request")
		}
		prs[m.PR] = true
		out := merge[attemptRecord]{milestones: m.milestones,
			Review: secondsBetween(m.ReviewRequestedAt, m.ReviewedAt),
			Queue:  secondsBetween(m.QueuedAt, m.MergedAt), Integration: secondsBetween(m.DecisionAt, m.MergedAt)}
		slices.SortFunc(m.Attempts, func(x, y attemptInput) int {
			return cmp.Or(cmp.Compare(x.Run.ID, y.Run.ID), cmp.Compare(x.Run.Attempt, y.Run.Attempt))
		})
		groups := map[string]bool{}
		inventories := map[retryPlan]retryInventory{}
		for _, in := range m.Attempts {
			a, err := recordAttempt(in)
			if err != nil {
				return report, fmt.Errorf("PR %d run %d attempt %d: %w", m.PR, in.Run.ID, in.Run.Attempt, err)
			}
			if c := in.Results; c != nil && c.Source.PullRequest != 0 && c.Source.PullRequest != m.PR {
				return report, fmt.Errorf("PR %d run %d: comparison belongs to another pull request", m.PR, in.Run.ID)
			}
			prior := seenRuns[in.Run.ID]
			if err := a.checkHistory(prior, m.MergeSHA, seenJobs); err != nil {
				return report, fmt.Errorf("run %d: %w", in.Run.ID, err)
			}
			a.checkRetryPlan(inventories, in.Results)
			seenRuns[in.Run.ID] = in
			if a.Phase == phaseGroup && a.Run.HeadSHA != "" {
				groups[a.Run.HeadSHA] = true
			}
			out.Attempts = append(out.Attempts, a)
		}
		out.Rebuilds = max(0, len(groups)-1)
		report.Merges = append(report.Merges, out)
	}
	return report, nil
}

type retryPlan struct {
	runID                    int64
	event, testedSHA, digest string
}

type retryInventory struct {
	jobs  map[string]bool
	lanes map[laneKey]map[string]bool
}

// The digest covers the expected checks and lanes. Compare case IDs within
// each lane because the same case can run on multiple Kubernetes versions.
func (c *comparison) inventory() retryInventory {
	inv := retryInventory{jobs: map[string]bool{}, lanes: map[laneKey]map[string]bool{}}
	for _, job := range c.Jobs {
		inv.jobs[job.Name] = true
	}
	for _, lane := range c.Lanes {
		cases := map[string]bool{}
		for _, item := range lane.Cases {
			cases[item.ID] = true
		}
		inv.lanes[laneKey{lane.ID, lane.Kubernetes}] = cases
	}
	return inv
}

// Only a consistent required comparison can replace a prior inventory.
func (a *attemptRecord) checkRetryPlan(inventories map[retryPlan]retryInventory, c *comparison) {
	if c == nil || c.Plan.SHA256 == "" || a.Coverage != passed {
		return
	}
	key := retryPlan{a.Run.ID, a.Run.Event, a.TestedSHA, c.Plan.SHA256}
	next := c.inventory()
	if prior, ok := inventories[key]; ok {
		for name := range prior.jobs {
			if !next.jobs[name] {
				a.issue("retry omits jobs from the same plan")
				break
			}
		}
		if !maps.EqualFunc(prior.lanes, next.lanes, maps.Equal) {
			a.issue("retry changes lanes or cases from the same plan")
		}
	}
	if a.Coverage == passed {
		inventories[key] = next
	}
}

func (a *attemptRecord) checkHistory(prior attemptInput, mergeSHA string, seen map[int64]bool) error {
	r := a.Run
	if prior.Run.Attempt >= r.Attempt {
		return errors.New("duplicate or overlapping attempts")
	}
	if prior.Run.ID != 0 && (prior.Workflow != a.Workflow || prior.Phase != a.Phase || prior.Run.HeadSHA != r.HeadSHA ||
		prior.TestedSHA != "" && a.TestedSHA != "" && prior.TestedSHA != a.TestedSHA) {
		return errors.New("attempt identity changed")
	}
	if r.Attempt != prior.Run.Attempt+1 {
		a.issue("missing earlier attempt")
	}
	if r.Conclusion == "" || r.HeadSHA == "" {
		a.issue("incomplete run snapshot")
	}
	if a.Phase != phasePR && a.Phase != phaseGroup && a.Phase != phasePost {
		return errors.New("unknown phase")
	}
	if a.Phase == phasePost && (mergeSHA == "" || r.HeadSHA != mergeSHA ||
		a.TestedSHA != "" && a.TestedSHA != mergeSHA) {
		a.issue("verify landed revision")
	}
	if a.Workflow == "CI" && a.Gate == "" {
		a.issue("missing CI gate")
	}
	for _, job := range a.Jobs {
		if job.Origin == inherited {
			continue
		}
		if seen[job.ID] {
			return fmt.Errorf("job %d counted twice", job.ID)
		}
		seen[job.ID] = true
	}
	return nil
}

func seconds(value *float64) string {
	if value == nil {
		return unknown
	}
	return fmt.Sprintf("%.1fs", *value)
}

func show(o *observation) string {
	if o == nil {
		return unknown
	}
	name := escape(o.Job)
	if o.Step != "" {
		name += " / " + escape(o.Step)
	}
	return fmt.Sprintf("%s (%d, %s, %s)", name, o.ID, escape(o.Conclusion), seconds(o.Seconds))
}

func (a attemptRecord) describe(b *strings.Builder) {
	if a.Comparison != "" && a.Comparison != a.Coverage {
		fmt.Fprintf(b, "Reported plan comparison %s. Check the evidence limits below.\n\n", escape(a.Comparison))
	}
	fmt.Fprintf(b, "First relevant result %s. First observed failure %s.\n\n", show(a.FirstRelevant), show(a.FirstFailure))
	fmt.Fprintf(b, "Measured execution %s. Inherited %d, skipped %d, unknown origin %d, unknown execution time %d.\n\n",
		seconds(a.Measured), a.Inherited, a.Skipped, a.Unverified, a.UnknownTimes)
	if a.AdvisoryFailure != nil {
		fmt.Fprintf(b, "Advisory failure %s. Inspect this separately from the gate.\n\n", show(a.AdvisoryFailure))
	}
	if a.Workflow == "CI" {
		var fresh, reused int
		for _, j := range a.Jobs {
			if j.Class != validation {
				continue
			}
			switch j.Origin {
			case current:
				fresh++
			case inherited:
				reused++
			}
		}
		fmt.Fprintf(b, "Validation jobs excluding the gate, Edge and advisory work: %d current, %d inherited.\n\n",
			fresh, reused)
	}
	for _, state := range slices.Sorted(maps.Keys(a.Cases)) {
		fmt.Fprintf(b, "- Cases %s: %d\n", escape(state), a.Cases[state])
	}
	if a.Diagnosis != "" {
		fmt.Fprintf(b, "Reported symptom: %s.\n\n", escape(a.Diagnosis))
	}
	if len(a.Issues) > 0 {
		fmt.Fprintf(b, "Evidence limits: %s.\n\n", strings.Join(a.Issues, ", "))
	}
	if a.FirstFailure == nil && !failed(a.Run.Conclusion) && len(a.Issues) == 0 {
		return
	}
	switch {
	case a.Phase == phasePost || a.Run.Event == "push":
		b.WriteString("**Integration** — check the landed revision and the first affected job before proceeding.\n\n")
	case a.Phase == phaseGroup || a.Run.Event == "merge_group" || a.Run.Attempt > 1:
		b.WriteString("**Integration** — compare the original failure, retries and combined inputs.\n\n")
	default:
		b.WriteString("**Author** — check the first failed step. Compare planned work with results.json.\n\n")
	}
}

func historyMarkdown(report history[attemptRecord]) string {
	var b strings.Builder
	b.WriteString("# CI history (advisory)\n\nGitHub determines check outcomes. Missing evidence remains unknown.\n\n")
	writeOverview(&b, report)
	for _, m := range report.Merges {
		fmt.Fprintf(&b, "## PR #%d\n\nReview %s. Queue to merge %s. Decision to merge %s. Observed group rebuilds %d.\n\n",
			m.PR, seconds(m.Review), seconds(m.Queue), seconds(m.Integration), m.Rebuilds)
		for _, c := range m.Checks {
			fmt.Fprintf(&b, "- %s — %s, %s after opening\n", escape(c.Name),
				escape(cmp.Or(c.Conclusion, unknown)), seconds(secondsBetween(m.OpenedAt, c.CompletedAt)))
		}
		if len(m.Checks) == 0 {
			b.WriteString("Check inventory unknown.\n")
		}
		if len(m.Attempts) == 0 {
			b.WriteString("No attempts supplied.\n")
		}
		for _, a := range m.Attempts {
			fmt.Fprintf(&b, "\n### %s · %s · run %d attempt %d\n\nWorkflow %s. Gate %s. Coverage %s.\n\n",
				escape(a.Workflow), escape(a.Phase), a.Run.ID, a.Run.Attempt, escape(cmp.Or(a.Run.Conclusion, unknown)),
				escape(cmp.Or(a.Gate, unknown)), escape(a.Coverage))
			a.describe(&b)
		}
	}
	return b.String()
}

// Sum only measured executions. Workflow names and phases are independent cost
// boundaries. Edge qualification inside CI is separate from Edge publication.
func writeOverview(b *strings.Builder, report history[attemptRecord]) {
	type totals struct {
		measured, unavailable, reused, slow, missingWait int
		execution                                        float64
	}
	groups := map[string]totals{}
	var retries, repeatFailures, afterMerge, coverageGaps int
	for _, m := range report.Merges {
		failures := map[int64]bool{}
		for _, a := range m.Attempts {
			if a.Run.Attempt > 1 {
				retries++
			}
			if a.FirstFailure != nil || failed(a.Run.Conclusion) {
				if failures[a.Run.ID] {
					repeatFailures++
				}
				failures[a.Run.ID] = true
				if a.Phase == phasePost {
					afterMerge++
				}
			}
			if a.Workflow == "CI" && a.Coverage != passed {
				coverageGaps++
			}
			for _, j := range a.Jobs {
				if j.Origin == conclusionSkipped {
					continue
				}
				key := a.Phase + " / " + a.Workflow + " / " + j.Class
				t := groups[key]
				switch {
				case j.Origin == inherited:
					t.reused++
				case j.Duration == nil:
					t.unavailable++
				default:
					t.measured++
					t.execution += *j.Duration
				}
				if j.Origin == current {
					if j.Wait == nil {
						t.missingWait++
					} else if *j.Wait >= 120 {
						t.slow++
					}
				}
				groups[key] = t
			}
		}
	}
	fmt.Fprintf(b, "PRs %d · retries %d · repeated failing attempts %d · post-merge failures %d. "+
		"%d CI attempts lack a consistent passing plan comparison.\n\n",
		len(report.Merges), retries, repeatFailures, afterMerge, coverageGaps)
	b.WriteString("| Phase / workflow / work | Measured jobs | Runner min | Unknown time or origin | " +
		"Inherited | Wait ≥120s | Unknown wait |\n| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		t := groups[key]
		minutes := unknown
		if t.measured > 0 {
			minutes = fmt.Sprintf("%.2f", t.execution/60)
		}
		fmt.Fprintf(b, "| %s | %d | %s | %d | %d | %d | %d |\n", escape(key), t.measured, minutes,
			t.unavailable, t.reused, t.slow, t.missingWait)
	}
	b.WriteString("\n")
}
