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

func TestRetryPlanInventory(t *testing.T) {
	for _, samePlan := range []bool{true, false} {
		first, retry := passingRetry(t), passingRetry(t)
		first.Run.Attempt, first.Results.Run.Attempt = 1, 1
		for i := range retry.Jobs {
			retry.Jobs[i].ID += 100
		}
		// Drop a non-matrix job but keep its successful execution.
		retry.Results.Jobs = retry.Results.Jobs[1:]
		if !samePlan {
			retry.Results.Plan.SHA256 = ""
		}
		report, err := collect(history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
			{milestones: milestones{PR: 42}, Attempts: []attemptInput{first, retry}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		rows := report.Merges[0].Attempts
		if rows[0].Coverage != passed || (rows[1].Coverage == passed) == samePlan ||
			!slices.Contains(rows[1].Issues, "verify validation jobs outside the comparison") {
			t.Fatalf("same plan %t: %s %s %v", samePlan, rows[0].Coverage, rows[1].Coverage, rows[1].Issues)
		}
	}
}
