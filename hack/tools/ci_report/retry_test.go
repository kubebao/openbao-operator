package main

import (
	"slices"
	"strings"
	"testing"
)

func TestRetryFailureNeedsCurrentExecution(t *testing.T) {
	first := attempt(10, 1, failure, testJob(1, "Unit Tests", failure, 100, 120))
	retry := attempt(10, 2, success, testJob(2, "Unit Tests", failure, 201, 220),
		testJob(3, measurementJob, failure, 201, 225))
	for i := range retry.Jobs {
		retry.Jobs[i].StartedAt = nil
		retry.Jobs[i].Steps = []actionStep{testJob(8, "early failure", failure, 201, 205).actionStep}
	}
	report, err := collect(history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
		{milestones: milestones{PR: 42, MergeSHA: "main"}, Attempts: []attemptInput{first, retry}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	a := report.Merges[0].Attempts[1]
	if a.FirstFailure != nil || a.AdvisoryFailure != nil || a.Unverified != 2 ||
		a.Jobs[0].Conclusion != failure || a.Jobs[0].Origin != unknown || a.Jobs[1].Conclusion != failure ||
		!strings.Contains(historyMarkdown(report), "repeated failing attempts 0 · post-merge failures 1") {
		t.Fatalf("unverified failure counted: %+v", a)
	}
	retry.Jobs = append(retry.Jobs, testJob(4, "Confirmed", failure, 210, 230))
	a, err = recordAttempt(retry)
	if err != nil || a.FirstFailure == nil || a.FirstFailure.ID != 4 {
		t.Fatalf("lost current failure: %+v %v", a, err)
	}
}

func passingRetry(t *testing.T) attemptInput {
	t.Helper()
	var c comparison
	if err := readJSON("../ci_checks/testdata/results/passed.json", &c); err != nil {
		t.Fatal(err)
	}
	c.Run.Attempt = 2
	in := attempt(c.Run.ID, 2, success, testJob(1, "CI Required", success, 220, 223))
	in.Phase = phasePR
	in.Run.Event = "pull_request"
	in.Run.HeadSHA = strings.Repeat("a", 40)
	in.TestedSHA = c.Source.Commit
	in.Results = &c
	for i, j := range c.Jobs {
		in.Jobs = append(in.Jobs, testJob(int64(i)+2, j.Name, success, 201, 219))
	}
	return in
}

func TestRetryCoverageDependsOnRequiredWork(t *testing.T) {
	for _, job := range []string{"Prepare Edge Candidate", "Devenv Contract (advisory)", "CI Required", "Detect Changes"} {
		for _, origin := range []string{inherited, unknown} {
			t.Run(job+"/"+origin, func(t *testing.T) {
				in := passingRetry(t)
				optional := job == "Prepare Edge Candidate" || job == "Devenv Contract (advisory)"
				if optional {
					in.Jobs = append(in.Jobs, testJob(90, job, success, 201, 215))
				}
				for i := range in.Jobs {
					if in.Jobs[i].Name == job {
						if origin == inherited {
							in.Jobs[i].Attempt = 1
						} else {
							in.Jobs[i].StartedAt = nil
						}
					}
				}
				a, err := recordAttempt(in)
				if err != nil || (a.Coverage == passed) != optional || a.Gate != success ||
					!slices.Contains(a.Issues, "partial attempt") || a.Inherited+a.Unverified != 1 {
					t.Fatalf("wrong retry evidence: %+v %v", a, err)
				}
			})
		}
	}
}

func TestComparisonGaps(t *testing.T) {
	const pending = "in_progress"
	for _, tc := range []struct {
		name   string
		change func(*attemptInput)
	}{
		{"cancelled", func(a *attemptInput) { a.Run.Conclusion = cancelled }},
		{"omitted job", func(a *attemptInput) { a.Results.Jobs = slices.Delete(a.Results.Jobs, 1, 2) }},
		{"duplicate lane", func(a *attemptInput) { a.Results.Lanes[1] = a.Results.Lanes[0] }},
		{"job incomplete", func(a *attemptInput) { a.Jobs[1].Status = pending }},
		{"gate incomplete", func(a *attemptInput) { a.Jobs[0].Status = pending }},
		{"wrong gate", func(a *attemptInput) { a.Jobs[0].Name = "CI Supplementary" }},
		{"gate missing", func(a *attemptInput) { a.Jobs = a.Jobs[1:] }},
		{"failed validation step", func(a *attemptInput) { a.Jobs[1].Steps = []actionStep{{Conclusion: failure}} }},
		{"job skipped", func(a *attemptInput) { a.Jobs[1].Conclusion = conclusionSkipped }},
		{"missing lane cases", func(a *attemptInput) { a.Results.Lanes[0].Cases = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := passingRetry(t)
			tc.change(&in)
			got, err := recordAttempt(in)
			if err != nil || got.Coverage == passed || got.Comparison != passed {
				t.Fatalf("coverage %q, err %v", got.Coverage, err)
			}
		})
	}
}

func TestComparisonIdentity(t *testing.T) {
	for _, field := range []string{"event", "head", "pull request"} {
		t.Run(field, func(t *testing.T) {
			in := passingRetry(t)
			switch field {
			case "event":
				in.Results.Run.Event = "push"
			case "head":
				in.Results.Source.Head = in.TestedSHA
			case "pull request":
				in.Results.Source.PullRequest++
			}
			_, err := collect(history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
				{milestones: milestones{PR: 42}, Attempts: []attemptInput{in}},
			}})
			if err == nil {
				t.Fatal("accepted conflicting comparison")
			}
		})
	}
}

func planAttempt(t *testing.T, number int) attemptInput {
	t.Helper()
	in := passingRetry(t)
	in.Run.Attempt, in.Results.Run.Attempt = number, number
	for i := range in.Jobs {
		in.Jobs[i].ID += int64(number * 100)
	}
	return in
}

func retryHistory(t *testing.T, attempts ...attemptInput) []attemptRecord {
	t.Helper()
	report, err := collect(history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
		{milestones: milestones{PR: 42}, Attempts: attempts},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return report.Merges[0].Attempts
}

const comparisonFailed = "failed"

func TestRetryPlanInventory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*attemptInput)
	}{
		{"failed", func(a *attemptInput) {
			a.Results.Status = comparisonFailed
			a.Results.Problems = []string{"recorded job outside plan"}
		}},
		{"problems", func(a *attemptInput) { a.Results.Problems = []string{"plan mismatch"} }},
		{"supplementary", func(a *attemptInput) { a.Results.Scope = "supplementary" }},
		{"cancelled", func(a *attemptInput) { a.Run.Conclusion = cancelled }},
		{"invalid lane", func(a *attemptInput) { a.Results.Lanes[1] = a.Results.Lanes[0] }},
		{"unverified", func(a *attemptInput) { a.Results.Unverified = []string{"changes"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, retry := planAttempt(t, 1), planAttempt(t, 2)
			tc.change(&first)
			// Only the invalid first comparison lists the extra job.
			retry.Results.Jobs = retry.Results.Jobs[1:]
			retry.Jobs = slices.Delete(retry.Jobs, 1, 2)
			rows := retryHistory(t, first, retry)
			if rows[0].Coverage == passed || rows[0].Comparison != first.Results.Status ||
				rows[1].Coverage != passed || len(rows[1].Issues) != 0 {
				t.Fatalf("first %s, retry %s %v", rows[0].Coverage, rows[1].Coverage, rows[1].Issues)
			}
		})
	}
}

func TestRetryPlanAcrossAttempts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*attemptInput)
		wantOmission bool
	}{
		{"same plan", func(*attemptInput) {}, true},
		{"no digest", func(a *attemptInput) { a.Results.Plan.SHA256 = "" }, false},
		{"other digest", func(a *attemptInput) { a.Results.Plan.SHA256 = strings.Repeat("b", 64) }, false},
		{"other revision", func(a *attemptInput) {
			a.TestedSHA = strings.Repeat("d", 40)
			a.Results.Source.Commit = a.TestedSHA
		}, false},
		{"other run", func(a *attemptInput) {
			a.Run.ID++
			a.Results.Run.ID++
			a.Run.Attempt, a.Results.Run.Attempt = 1, 1
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, middle, last := planAttempt(t, 1), planAttempt(t, 2), planAttempt(t, 3)
			middle.Results = nil
			middle.TestedSHA = ""
			middle.Run.Conclusion = failure
			middle.Jobs[1].Conclusion = failure
			// Drop a non-matrix job but keep its successful execution.
			last.Results.Jobs = last.Results.Jobs[1:]
			tc.change(&last)
			rows := retryHistory(t, first, middle, last)
			if rows[0].Coverage != passed || rows[1].FirstFailure == nil || rows[1].FirstFailure.ID != middle.Jobs[1].ID ||
				rows[2].Comparison != passed || (rows[2].Coverage == passed) == tc.wantOmission ||
				!slices.Contains(rows[2].Issues, "verify validation jobs outside the comparison") {
				t.Fatalf("first %s, failure %v, retry %s %v", rows[0].Coverage, rows[1].FirstFailure,
					rows[2].Coverage, rows[2].Issues)
			}
		})
	}
}

func TestRetryOmissionDoesNotReplaceInventory(t *testing.T) {
	for _, status := range []string{passed, comparisonFailed} {
		first, middle, last := planAttempt(t, 1), planAttempt(t, 2), planAttempt(t, 3)
		middle.Results.Status = status
		middle.Results.Jobs = middle.Results.Jobs[1:]
		last.Results.Jobs = last.Results.Jobs[1:]
		rows := retryHistory(t, first, middle, last)
		if rows[1].Coverage == passed || rows[1].Comparison != status ||
			rows[2].Coverage == passed || !slices.Contains(rows[2].Issues, "retry omits jobs from the same plan") {
			t.Fatalf("middle %s, final %s %v", rows[1].Coverage, rows[2].Coverage, rows[2].Issues)
		}
	}
}

func TestRetryCaseInventory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*comparison)
		wantPass bool
	}{
		{"dropped case", func(c *comparison) { c.Lanes[0].Cases = c.Lanes[0].Cases[1:] }, false},
		{"extra case", func(c *comparison) {
			extra := c.Lanes[0].Cases[0]
			extra.ID = "additional-case"
			c.Lanes[0].Cases = append(c.Lanes[0].Cases, extra)
		}, false},
		{"substituted case", func(c *comparison) { c.Lanes[0].Cases[0].ID = "substitute" }, false},
		{"swapped cases between lanes", func(c *comparison) {
			left, right := c.Lanes[0].Cases, c.Lanes[1].Cases
			left[0], right[0] = right[0], left[0]
		}, false},
		{"changed lane", func(c *comparison) { c.Lanes[0].ID = "another-lane" }, false},
		{"changed version", func(c *comparison) { c.Lanes[0].Kubernetes = "1.38.0" }, false},
		{"reordered", func(c *comparison) {
			slices.Reverse(c.Lanes)
			slices.Reverse(c.Lanes[0].Cases)
		}, true},
		{"missing digest", func(c *comparison) {
			c.Plan.SHA256 = ""
			c.Lanes[0].Cases = c.Lanes[0].Cases[1:]
		}, true},
		{"different plan", func(c *comparison) {
			c.Plan.SHA256 = strings.Repeat("e", 64)
			c.Lanes[0].Cases = c.Lanes[0].Cases[1:]
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, retry := planAttempt(t, 1), planAttempt(t, 2)
			// Give each Kubernetes version a distinct case alongside a shared one.
			first.Results.Lanes[1].Cases[0].ID = "version-specific"
			retry.Results.Lanes[1].Cases[0].ID = first.Results.Lanes[1].Cases[0].ID
			tc.change(retry.Results)
			row := retryHistory(t, first, retry)[1]
			if row.Comparison != passed || (row.Coverage == passed) != tc.wantPass {
				t.Fatalf("comparison %s, coverage %s, issues %v", row.Comparison, row.Coverage, row.Issues)
			}
		})
	}
}

func TestRetryCaseMismatchPreservesInventory(t *testing.T) {
	var attempts []attemptInput
	for i := 1; i <= 6; i++ {
		attempts = append(attempts, planAttempt(t, i))
	}
	attempts[1].Results = nil
	attempts[2].Results.Status = comparisonFailed
	for _, in := range attempts[3:5] {
		in.Results.Lanes[0].Cases = in.Results.Lanes[0].Cases[1:]
	}
	attempts[4].Results.Jobs = attempts[4].Results.Jobs[1:]
	rows := retryHistory(t, attempts...)
	for _, row := range rows[3:5] {
		if row.Comparison != passed || row.Coverage == passed || row.Cases[passed] != 3 ||
			!slices.Contains(row.Issues, "retry changes lanes or cases from the same plan") {
			t.Fatalf("attempt %d lost prior case evidence: %v", row.Run.Attempt, row.Issues)
		}
	}
	if !slices.Contains(rows[4].Issues, "retry omits jobs from the same plan") || rows[5].Coverage != passed {
		t.Fatalf("job omission %v, corrected retry %s", rows[4].Issues, rows[5].Coverage)
	}
}
