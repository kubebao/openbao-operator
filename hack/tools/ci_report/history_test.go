package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func at(second int64) *time.Time {
	v := time.Unix(second, 0).UTC()
	return &v
}

func attempt(id int64, number int, result string, jobs ...actionJob) attemptInput {
	return attemptInput{Workflow: "CI", Phase: phasePost, Jobs: jobs, TestedSHA: "main",
		Run: workflowRun{ID: id, Attempt: number, CreatedAt: *at(99), StartedAt: *at(int64(number) * 100),
			Event: "push", HeadSHA: "main", Conclusion: result}}
}

// Synthetic rows reproduce the changed job IDs and copied execution intervals
// on run 51858869330. The gate runs in addition to the 39 planned jobs.
func TestPartialRetry1171(t *testing.T) {
	first := attempt(51858869330, 1, failure, testJob(1, "Envtest Integration", failure, 100, 140),
		testJob(2, "CI Required", failure, 140, 145))
	retry := attempt(51858869330, 2, success, testJob(3, "Envtest Integration", success, 202, 222),
		testJob(4, "CI Required", success, 222, 230))
	for i := range int64(38) {
		j := testJob(i+10, fmt.Sprintf("validation %d", i), success, 101, 110)
		first.Jobs = append(first.Jobs, j)
		j.ID += 100
		j.Attempt = 2
		retry.Jobs = append(retry.Jobs, j)
	}
	retry.Jobs = append(retry.Jobs, testJob(200, "Prepare Edge Candidate", success, 101, 110),
		testJob(201, "Devenv Contract (advisory)", success, 102, 108),
		testJob(202, measurementJob, failure, 230, 232))
	retry.Jobs[0].CreatedAt = at(200)
	first.Relevant = []int64{1}
	retry.Relevant = []int64{3}
	input := history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
		{milestones: milestones{PR: 1171, MergeSHA: "main"}, Attempts: []attemptInput{retry, first}},
	}}
	report, err := collect(input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(historyMarkdown(report), "1 current, 38 inherited") ||
		!strings.Contains(historyMarkdown(report), "Advisory failure CI Measurement") {
		t.Fatal("wrong validation count or missing advisory failure")
	}
	rows := report.Merges[0].Attempts
	if len(rows) != 2 || rows[0].FirstFailure.ID != 1 || *rows[0].FirstRelevant.Seconds != 41 ||
		*rows[0].Measured != 387 || rows[1].Inherited != 40 || *rows[1].Measured != 30 ||
		*rows[1].Jobs[0].Wait != 2 || rows[1].Jobs[2].Duration != nil || rows[1].FirstFailure != nil ||
		!slices.Contains(rows[1].Issues, "partial attempt") {
		t.Fatal("lost original or counted inherited work")
	}
}

func TestRepeatedFailure1155AndFirstPass1172(t *testing.T) {
	retries := make([]attemptInput, 0, 2)
	for i, id := range []int64{159634522947, 159651503161} {
		start := int64(i+1) * 100
		a := attempt(51643011420, i+1, failure, testJob(id, "E2E (Backup)", failure, start, start+50))
		a.Diagnosis = "operation-lock-timeout"
		a.Jobs[0].Steps = []actionStep{
			testJob(4, "cleanup", failure, start+30, start+48).actionStep,
			testJob(3, "Run E2E Tests", failure, start, start+29).actionStep,
		}
		retries = append(retries, a)
	}
	pass := attempt(51928070818, 1, success, testJob(8, "CI Required", success, 111, 113))
	for i := range int64(44) {
		pass.Jobs = append(pass.Jobs, testJob(i+100, "planned", success, 101, 111))
	}
	input := history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{
		{milestones: milestones{PR: 1155, MergeSHA: "main"}, Attempts: retries},
		{milestones: milestones{PR: 1172, MergeSHA: "main"}, Attempts: []attemptInput{pass}},
	}}
	dir := t.TempDir()
	path := filepath.Join(dir, "input.json")
	writeJSONFixture(t, path, input)
	out, md := filepath.Join(dir, "out.json"), filepath.Join(dir, "report.md")
	if err := run([]string{"--history", path, "--json-out", out, "--markdown-out", md}); err != nil {
		t.Fatal(err)
	}
	var report history[attemptRecord]
	if err := readJSON(out, &report); err != nil {
		t.Fatal(err)
	}
	result := report.Merges[1].Attempts[0]
	if len(result.Jobs) != 45 || result.Gate != success || result.FirstFailure != nil || result.Coverage != unknown {
		t.Fatalf("first pass = %+v", result)
	}
	data, err := os.ReadFile(md)
	if err != nil || strings.Count(string(data), "operation-lock-timeout") != 2 ||
		strings.Count(string(data), "Run E2E Tests") != 2 || strings.Contains(string(data), "cleanup") {
		t.Fatal(err, string(data))
	}
}

func TestSeparateWorkflowsAndMilestones(t *testing.T) {
	m := merge[attemptInput]{milestones: milestones{PR: 42, OpenedAt: at(1), ReviewRequestedAt: at(2),
		ReviewedAt: at(12), QueuedAt: at(15), DecisionAt: at(14), MergedAt: at(20), MergeSHA: "main",
		Checks: []check{{Name: "DCO", Conclusion: success, CompletedAt: at(5)}}}}
	for i, name := range []string{"CI", "CodeQL", "CI", "Publish Edge", "Operator benchmarks"} {
		id := int64(i + 1)
		a := attempt(id, 1, success, testJob(id, name, success, 100, 103))
		a.Workflow = name
		if i < 3 {
			a.Phase = phaseGroup
			a.Run.Event = "merge_group"
			a.Run.HeadSHA = "group1"
		}
		if i == 2 {
			a.Run.HeadSHA = "group2"
		}
		m.Attempts = append(m.Attempts, a)
	}
	report, err := collect(history[attemptInput]{Version: 1, Merges: []merge[attemptInput]{m}})
	if err != nil {
		t.Fatal(err)
	}
	got := report.Merges[0]
	if got.Rebuilds != 1 || *got.Queue != 5 || *got.Integration != 6 || *got.Review != 10 || len(got.Attempts) != 5 {
		t.Fatalf("wrong milestones: %+v", got)
	}
	for _, want := range []string{"DCO", "CodeQL", "Publish Edge", "Operator benchmarks", "post-merge", "group"} {
		if !strings.Contains(historyMarkdown(report), want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestIncompleteAndContradictoryEvidence(t *testing.T) {
	a := attempt(1, 1, success, testJob(1, "CI Required", success, 100, 100), testJob(2, "suite", "cancelled", 100, 99),
		testJob(3, "omitted", conclusionSkipped, 100, 110))
	a.Jobs[1].Steps = []actionStep{testJob(4, "first", failure, 100, 101).actionStep}
	if err := json.Unmarshal([]byte(`{"version":1,"status":"passed","gate":"success","run":{"id":1,"attempt":1},
 "source":{"commit":"main"},"jobs":[{"name":"suite","result":"success"}],
 "lanes":[{"cases":[{"id":"a","result":"failed"},{"id":"b","result":"skipped"},
 {"id":"c","result":"skipped"},{"id":"d","result":"missing"}]}]}`), &a.Results); err != nil {
		t.Fatal(err)
	}
	got, err := recordAttempt(a)
	if err != nil || *got.Measured != 0 || got.UnknownTimes != 1 || got.Skipped != 1 || got.FirstFailure.Step != "first" ||
		got.Cases["skipped"] != 2 || got.Cases["failed"] != 1 || got.Cases["missing"] != 1 || got.Coverage == "passed" {
		t.Fatalf("contradiction accepted: %+v %v", got, err)
	}
	a.Results.Run.Attempt++
	if _, err := recordAttempt(a); err == nil {
		t.Fatal("stale comparison accepted")
	}
}

func TestUnknownAttemptInputs(t *testing.T) {
	a := attempt(1, 2, success, testJob(1, "job", success, 200, 210))
	a.Run.StartedAt = time.Time{}
	got, err := recordAttempt(a)
	if err != nil || got.Measured != nil || got.Unverified != 1 || got.Jobs[0].Wait != nil || got.FirstRelevant != nil {
		t.Fatalf("invented retry time: %+v %v", got, err)
	}
	a.Jobs[0].Name = "Detect Changes"
	if _, err := summarize(a.Run, a.Jobs, routingRecord{}); err == nil {
		t.Fatal("accepted uncertain routing evidence")
	}
	for _, input := range []history[attemptInput]{
		{}, {Version: 2},
		{Version: 1, Merges: []merge[attemptInput]{{milestones: milestones{PR: 1}, Attempts: []attemptInput{a, a}}}},
	} {
		if _, err := collect(input); err == nil {
			t.Fatal("accepted invalid history")
		}
	}
}

func TestSanitizedSummary(t *testing.T) {
	const name = "step\n::error::alert\r%0A|[x](https://example.com)<img>\x1b[0m@foo"
	a := attempt(1, 1, failure, testJob(1, name, failure, 100, 101))
	a.Run.URL = name
	s, err := summarize(a.Run, a.Jobs, routingRecord{Reason: name})
	if err != nil {
		t.Fatal(err)
	}
	s.Specs = []specTiming{{State: name, Name: name}}
	for _, bad := range []string{"::", "%0A", "[x]", "<img>", "\x1b", "@foo", "https://"} {
		if strings.Contains(markdown(s), bad) {
			t.Errorf("unsafe output %q", bad)
		}
	}
}

func TestImportPlanComparison(t *testing.T) {
	for _, status := range []string{"passed", "failed"} {
		var c comparison
		if err := readJSON("../ci_checks/testdata/results/"+status+".json", &c); err != nil {
			t.Fatal(err)
		}
		in := attempt(c.Run.ID, c.Run.Attempt, success, testJob(1, "CI Required", success, 110, 120))
		in.Results = &c
		in.TestedSHA = c.Source.Commit
		in.Phase = phasePR
		in.Run.Event = "pull_request"
		in.Run.HeadSHA = c.Source.Head
		for i, j := range c.Jobs {
			in.Jobs = append(in.Jobs, testJob(int64(i)+2, j.Name, success, 101, 110))
		}
		a, err := recordAttempt(in)
		if err != nil || a.Coverage != status || (status == "failed" && a.Cases["skipped"] != 1) {
			t.Fatalf("comparison: %+v %v", a, err)
		}
		in.Jobs = in.Jobs[:1]
		if a, err := recordAttempt(in); err != nil || a.Coverage == passed {
			t.Fatal("missing validation accepted")
		}
	}
}
