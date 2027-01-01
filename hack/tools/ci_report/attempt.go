package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// attemptInput uses the run-attempt endpoint, not the latest state of a run.
type attemptInput struct {
	Workflow  string      `json:"workflow"`
	Phase     string      `json:"phase"`
	Run       workflowRun `json:"run"`
	TestedSHA string      `json:"testedSHA"`
	Jobs      []actionJob `json:"jobs"`
	Relevant  []int64     `json:"relevantJobIDs"`
	Diagnosis string      `json:"diagnosis"`
	Results   *comparison `json:"results"`
}

// Only import the identity and outcomes from ci_checks results. In particular,
// never copy free-form problem descriptions, log lines or assertion messages.
type comparison struct {
	Version                         int
	Status, Gate, Scope             string
	Problems, Inherited, Unverified []string
	Run                             struct {
		ID      int64
		Attempt int
		Event   string
	}
	Source struct {
		Commit, Head string
		PullRequest  int
	}
	Plan  struct{ SHA256 string }
	Jobs  []struct{ Job, Name, Result string }
	Lanes []struct {
		ID, Kubernetes, Result string
		Cases                  []struct{ ID, Result string }
	}
}

type observation struct {
	ID         int64      `json:"id"`
	Job        string     `json:"job"`
	Step       string     `json:"step,omitempty"`
	Conclusion string     `json:"conclusion"`
	At         *time.Time `json:"at"`
	Seconds    *float64   `json:"seconds"`
}

type execution struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Conclusion string   `json:"conclusion"`
	Class      string   `json:"class"`
	Origin     string   `json:"origin"`
	Wait       *float64 `json:"waitSeconds"`
	Duration   *float64 `json:"executionSeconds"`
}

type attemptRecord struct {
	Version         int            `json:"version"`
	Workflow        string         `json:"workflow"`
	Phase           string         `json:"phase"`
	Run             workflowRun    `json:"run"`
	TestedSHA       string         `json:"testedSHA,omitempty"`
	Diagnosis       string         `json:"diagnosis,omitempty"`
	FirstRelevant   *observation   `json:"firstRelevant"`
	AdvisoryFailure *observation   `json:"firstAdvisoryFailure"`
	FirstFailure    *observation   `json:"firstFailure"`
	Jobs            []execution    `json:"jobs"`
	Gate            string         `json:"gate,omitempty"`
	Comparison      string         `json:"comparison,omitempty"`
	Coverage        string         `json:"coverage"`
	Cases           map[string]int `json:"cases,omitempty"`
	Inherited       int            `json:"inherited"`
	Skipped         int            `json:"skipped"`
	Unverified      int            `json:"unverified"`
	UnknownTimes    int            `json:"unknownExecutionTimes"`
	Measured        *float64       `json:"measuredSeconds"`
	Issues          []string       `json:"issues,omitempty"`
}

const (
	edgeClass  = "edge"
	validation = "validation"
	advisory   = "advisory"
	current    = "current"
	passed     = "passed"
	completed  = "completed"
	inherited  = "inherited"
	unknown    = "unknown"
	success    = "success"
	failure    = "failure"
	phasePR    = "pr"
	phaseGroup = "group"
	phasePost  = "post-merge"
)

func secondsBetween(start, end *time.Time) *float64 {
	if start == nil || end == nil || start.IsZero() || end.IsZero() || end.Before(*start) {
		return nil
	}
	seconds := end.Sub(*start).Seconds()
	return &seconds
}

// GitHub can assign new IDs and the current attempt number to copied rows.
// A retry's creation time belongs to the original run.
func origin(run workflowRun, j actionJob) string {
	switch {
	case j.Conclusion == conclusionSkipped:
		return conclusionSkipped
	case j.Attempt > 0 && j.Attempt < run.Attempt:
		return inherited
	case run.Attempt == 1:
		return current
	case run.StartedAt.IsZero() || j.StartedAt == nil || j.StartedAt.IsZero():
		return unknown
	case j.StartedAt.Before(run.StartedAt):
		return inherited
	default:
		return current
	}
}

func (a *attemptRecord) note(message string) {
	if !slices.Contains(a.Issues, message) {
		a.Issues = append(a.Issues, message)
	}
}

// Only contradictions in required evidence invalidate a passing comparison.
func (a *attemptRecord) issue(message string) {
	a.note(message)
	if a.Coverage == passed {
		a.Coverage = "inconsistent"
	}
}

func (a *attemptRecord) observe(first **observation, job actionJob, step string, result actionStep) {
	start := a.Run.StartedAt
	if a.Run.Attempt == 1 {
		start = a.Run.CreatedAt
	}
	at := result.FinishedAt
	if *first != nil {
		previous := (*first).At
		if previous == nil || at == nil {
			a.note("event order uncertain")
		}
		if at == nil || previous != nil && !at.Before(*previous) {
			return
		}
	}
	*first = &observation{job.ID, job.Name, step, result.Conclusion, at, secondsBetween(&start, at)}
}

func failed(result string) bool {
	return result == failure || result == "timed_out" || result == "startup_failure" || result == "action_required"
}

// Keep preparation and advisory jobs outside the validation count. Only the
// matching results.json can establish which jobs were actually planned.
func jobClass(workflow, name string) string {
	switch {
	case strings.HasSuffix(name, "(advisory)"):
		return advisory
	// Older pull request runs used a separate gate for drafts.
	case name == "CI Required" || name == "CI Draft" || name == "CodeQL Required" || name == "CI Supplementary":
		return "gate"
	case workflow != "CI":
		return "workflow"
	case category(name) == edgeClass:
		return edgeClass
	default:
		return validation
	}
}

func (a *attemptRecord) addJob(j actionJob, relevant bool) error {
	if j.RunID != 0 && j.RunID != a.Run.ID || j.Attempt > a.Run.Attempt || j.HeadSHA != "" && j.HeadSHA != a.Run.HeadSHA {
		return fmt.Errorf("job %d does not match the attempt", j.ID)
	}
	class := jobClass(a.Workflow, j.Name)
	if class == "gate" {
		if a.Gate != "" {
			return errors.New("duplicate gate")
		}
		a.Gate = j.Conclusion
		if j.Conclusion != success {
			a.note("gate did not succeed")
		}
	}
	if a.Run.Conclusion == success && j.Conclusion == cancelled && class != advisory {
		a.note("success with cancelled work")
	}
	if j.Status != completed || j.Conclusion == "" {
		a.note("incomplete job snapshot")
	}
	row := execution{ID: j.ID, Name: j.Name, Class: class, Conclusion: j.Conclusion, Origin: origin(a.Run, j)}
	switch row.Origin {
	case inherited:
		a.Inherited++
	case conclusionSkipped:
		a.Skipped++
	case unknown:
		a.Unverified++
	default:
		row.Wait = secondsBetween(j.CreatedAt, j.StartedAt)
		duration, err := duration(j.actionStep)
		if err != nil {
			return err
		}
		row.Duration = duration
		if duration == nil {
			a.UnknownTimes++
		} else {
			if a.Measured == nil {
				a.Measured = new(float64)
			}
			*a.Measured += *duration
		}
		if relevant && j.Status == completed && (j.Conclusion == success || failed(j.Conclusion)) {
			a.observe(&a.FirstRelevant, j, "", j.actionStep)
		}
	}
	a.Jobs = append(a.Jobs, row)
	if row.Origin == current {
		first := &a.FirstFailure
		if row.Class == advisory {
			first = &a.AdvisoryFailure
		}
		for _, step := range j.Steps {
			if failed(step.Conclusion) {
				a.observe(first, j, step.Name, step)
			}
		}
		if failed(j.Conclusion) {
			a.observe(first, j, "", j.actionStep)
		}
	}
	return nil
}

func (a *attemptRecord) compare(c *comparison, jobs []actionJob) error {
	if c == nil {
		return nil
	}
	if c.Version != 1 || c.Run.ID != a.Run.ID || c.Run.Attempt != a.Run.Attempt ||
		c.Run.Event != "" && c.Run.Event != a.Run.Event ||
		c.Source.Head != "" && c.Source.Head != a.Run.HeadSHA ||
		c.Source.Commit == "" || c.Source.Commit != a.TestedSHA || a.Workflow != "CI" {
		return errors.New("comparison does not match tested input")
	}
	a.Comparison, a.Coverage = c.Status, c.Status
	if len(c.Problems)+len(c.Inherited)+len(c.Unverified) > 0 || c.Scope != "required" {
		a.issue("comparison has gaps or supplementary scope")
	}
	if c.Status != passed || len(c.Jobs) == 0 || c.Gate != success || a.Gate != c.Gate {
		a.issue("check plan and gate evidence")
	}
	a.compareJobs(c, jobs)
	return nil
}

func (a *attemptRecord) compareJobs(c *comparison, jobs []actionJob) {
	lanes := 0
	observed := map[string]bool{}
	for _, j := range jobs {
		if j.Conclusion == conclusionSkipped {
			continue
		}
		_, duplicate := observed[j.Name]
		observed[j.Name] = !duplicate && origin(a.Run, j) == current && j.Status == completed &&
			j.Conclusion == success && !slices.ContainsFunc(j.Steps, func(s actionStep) bool { return failed(s.Conclusion) })
	}
	if !observed["CI Required"] {
		a.issue("required gate missing, reused or unsuccessful")
	}
	delete(observed, "CI Required")
	changes := false
	for _, j := range c.Jobs {
		if j.Job == "e2e" || j.Job == "fork-e2e" {
			lanes++
		}
		if j.Job == "changes" {
			changes = true
		}
		if j.Result != success || !observed[j.Name] {
			a.issue("planned job missing, reused or unsuccessful")
		}
		delete(observed, j.Name)
	}
	if !changes {
		a.issue("missing change detection in comparison")
	}
	// Excluded checks can also run successfully. Their presence alone
	// cannot tell us whether the comparison omitted a required check.
	for name := range observed {
		if jobClass(a.Workflow, name) == validation {
			a.note("verify validation jobs outside the comparison")
			break
		}
	}
	if lanes != len(c.Lanes) {
		a.issue("lane count differs from job plan")
	}
	a.compareLanes(c)
}

type laneKey struct{ id, kubernetes string }

func (a *attemptRecord) compareLanes(c *comparison) {
	a.Cases = map[string]int{}
	seen := map[laneKey]bool{}
	for _, lane := range c.Lanes {
		key := laneKey{lane.ID, lane.Kubernetes}
		if seen[key] {
			a.issue("duplicate lane")
			continue
		}
		seen[key] = true
		if key.id == "" || key.kubernetes == "" {
			a.issue("missing lane identity")
		}
		if len(lane.Cases) == 0 || lane.Result != passed {
			a.issue("missing case evidence")
		}
		ids := map[string]bool{}
		for _, item := range lane.Cases {
			a.Cases[item.Result]++
			if item.ID == "" || ids[item.ID] || item.Result != passed {
				a.issue("check planned cases")
			}
			ids[item.ID] = true
		}
	}
}

func recordAttempt(in attemptInput) (attemptRecord, error) {
	r := in.Run
	a := attemptRecord{Version: 1, Workflow: in.Workflow, Phase: in.Phase, Run: r, TestedSHA: in.TestedSHA,
		Diagnosis: in.Diagnosis, Coverage: unknown}
	if r.ID < 1 || r.Attempt < 1 || in.Workflow == "" {
		return a, errors.New("missing workflow or attempt identity")
	}
	if in.Diagnosis != "" && in.Diagnosis != "operation-lock-timeout" {
		return a, errors.New("unknown diagnosis")
	}
	seen := map[int64]bool{}
	for _, j := range in.Jobs {
		if j.ID < 1 || seen[j.ID] || j.Name == "" {
			return a, errors.New("missing job identity or duplicate ID")
		}
		seen[j.ID] = true
		if j.Name == measurementJob && in.Phase == "" {
			continue
		}
		if err := a.addJob(j, slices.Contains(in.Relevant, j.ID)); err != nil {
			return a, err
		}
	}
	if len(a.Jobs) == 0 {
		a.note("no jobs")
	}
	if err := a.compare(in.Results, in.Jobs); err != nil {
		return a, err
	}
	if r.Conclusion == cancelled {
		a.issue("workflow cancelled")
	}
	if r.Conclusion == success && a.FirstFailure != nil {
		a.note("success with a recorded failure")
	}
	if a.Unverified > 0 || a.Inherited > 0 {
		a.note("partial attempt")
	}
	return a, nil
}
