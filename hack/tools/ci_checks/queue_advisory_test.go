package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestQueueComparisonUsesCumulativeBase(t *testing.T) {
	dir := previewRepo(t)
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "hack/docs/queue-rehearsal.txt"), "slot=1\n")
	first := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, ".github/scripts/queue-rehearsal.txt"), "slot=2\n")
	head := commitFixture(t, dir)

	artifacts := t.TempDir()
	ref := "refs/heads/gh-readonly-queue/" + trialBranch + "/pr-2-" + first
	path := filepath.Join(artifacts, "event.json")
	t.Setenv("GITHUB_EVENT_PATH", path)
	t.Setenv("GITHUB_EVENT_NAME", eventMergeGroup)
	t.Setenv("GITHUB_REF", ref)
	t.Setenv("GITHUB_REPOSITORY", "kubebao/openbao-operator")
	t.Setenv("GITHUB_SHA", head)
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_STEP_SUMMARY", filepath.Join(artifacts, "summary.md"))
	write := func(name string, value any) {
		t.Helper()
		if err := writeJSON(filepath.Join(artifacts, name), value); err != nil {
			t.Fatal(err)
		}
	}
	write("event.json", map[string]any{
		"action": "checks_requested",
		"merge_group": map[string]string{
			"base_sha": first, "head_sha": head, "head_ref": ref, "base_ref": "refs/heads/" + trialBranch,
		},
	})
	plan := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=merge_group")
	if plan.Expected.SHA != head || !plan.Expected.Checks["docs"] || !plan.Expected.Checks["workflow-lint"] {
		t.Fatalf("missing a queue entry in preview: %+v", plan)
	}
	baseFile := filepath.Join(artifacts, "ci-routing/queue-base")
	writeFile(t, baseFile, base+"\n")
	if err := os.Mkdir(filepath.Join(artifacts, "ci-measurements"), 0o750); err != nil {
		t.Fatal(err)
	}
	write("ci-routing/expected-checks.json", plan.Expected)
	write("ci-routing/routing.json", plan.Routing)
	write("ci-measurements/summary.json", map[string]any{
		"run": map[string]int{"run_attempt": 1}, "testedSHA": head,
		"expectedChecks": plan.Expected.Checks,
		"jobs":           []map[string]string{{"name": "Detect Changes", "conclusion": "success"}},
	})
	check := func(ok bool) {
		t.Helper()
		cmd := exec.Command("bash", "hack/ci/compare-plan.sh", artifacts)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); (err == nil) != ok {
			t.Fatalf("expected comparison success=%t, got %v\n%s", ok, err, output)
		}
	}
	check(true)
	writeFile(t, baseFile, first+"\n")
	check(false)
	writeFile(t, baseFile, base+"\n")
	t.Setenv("GITHUB_SHA", first)
	check(false)
	t.Setenv("GITHUB_SHA", head)
	if err := os.Remove(baseFile); err != nil {
		t.Fatal(err)
	}
	check(false)
}
