package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Run the actual Make target, matcher and matrix planner in a disposable Git repository.
func previewRepo(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	for _, path := range []string{"go.mod", "go.sum", "vendor", "hack/ci", "hack/tools", "test/e2e", "test/utils", "mk"} {
		dest := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, path), dest); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "Makefile"), "include mk/ci.mk\n")
	return dir
}

func laneCases(lane previewLane) []string {
	ids := lane["expected_case_ids"].([]any)
	cases := make([]string, 0, len(ids))
	for _, id := range ids {
		cases = append(cases, id.(string))
	}
	return cases
}

// trimmedBuild lets the Go cache reuse executables between copied checkouts.
const trimmedBuild = "-mod=vendor -trimpath"

func makePlan(t *testing.T, dir, base string, options ...string) changePlan {
	t.Helper()
	plan, err := tryPlan(dir, base, options...)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// tryPlan returns the output of a failed preview in its error.
func tryPlan(dir, base string, options ...string) (changePlan, error) {
	var plan changePlan
	cmd := exec.Command("make", append([]string{"--no-print-directory", "ci-plan", "CI_PLAN_BASE=" + base}, options...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS_VENDOR="+trimmedBuild)
	var log strings.Builder
	cmd.Stderr = &log
	data, err := cmd.Output()
	if err != nil {
		return plan, fmt.Errorf("make ci-plan: %w\n%s", err, &log)
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return plan, fmt.Errorf("invalid change plan: %w\n%s", err, data)
	}
	return plan, nil
}

func TestDirtyPreviewPreservesCheckout(t *testing.T) {
	dir := previewRepo(t)
	for _, name := range []string{
		"README.md", "internal/service/upgrade/old.go", ".github/actionlint.yaml", ".golangci.yml",
	} {
		writeFile(t, filepath.Join(dir, name), "base")
	}
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "website/new.md"), "committed")
	head := commitFixture(t, dir)
	gitCommand(t, dir, "mv", "internal/service/upgrade/old.go", "old.go")
	writeFile(t, filepath.Join(dir, "README.md"), "staged")
	gitCommand(t, dir, "add", "README.md")
	writeFile(t, filepath.Join(dir, "README.md"), "base")
	gitCommand(t, dir, "rm", ".github/actionlint.yaml")
	writeFile(t, filepath.Join(dir, ".ast-grep/rules/café\nrule.yml"), "untracked")
	writeFile(t, filepath.Join(dir, ".golangci.yml"), "unstaged")
	snapshot := func() []string {
		return []string{
			gitCommand(t, dir, "rev-parse", "HEAD"), gitCommand(t, dir, "ls-files", "-s"),
			gitCommand(t, dir, "diff", "--binary"), gitCommand(t, dir, "status", "--porcelain"),
			gitCommand(t, dir, "hash-object", ".ast-grep/rules/café\nrule.yml"),
		}
	}
	before := snapshot()
	plan := makePlan(t, dir, base)
	want := []string{".ast-grep/rules/café\nrule.yml", ".github/actionlint.yaml", ".golangci.yml", "README.md",
		"internal/service/upgrade/old.go", "old.go", "website/new.md"}
	if plan.Version != 1 || plan.Mode != localPreview || plan.Head != head || plan.Base != base ||
		!slices.Equal(plan.Paths, want) || !slices.Equal(plan.Reasons["lint"], []string{"go_quality", "ast_grep"}) ||
		!plan.Expected.E2E.Scopes["upgrade"] || !plan.Expected.Checks["workflow-lint"] {
		t.Fatalf("unexpected preview: %+v", plan)
	}
	if !slices.Equal(before, snapshot()) {
		t.Fatal("preview modified HEAD, index or working tree")
	}
	t.Chdir(dir)
	if err := preview([]string{"--base=" + base, "--mode=committed"}); err == nil {
		t.Fatal("dirty checkout accepted for committed comparison")
	}
}

func TestCommittedPreviewMatchesWorkflow(t *testing.T) {
	matrix := matrixPlanner(t)
	for _, tc := range []struct {
		name, removed, labels string
		paths                 []string
		fork                  bool
	}{
		{"AST lint", "", "", []string{".ast-grep/policy/architecture-boundaries.yml"}, false},
		{"workflow lint", "", "", []string{".github/actionlint.yaml"}, true},
		{"Go lint", "", "", []string{".golangci.yml"}, false},
		{"release docs", "", "", []string{".github/pull_request_template.md", "SECURITY.md",
			"website/content/contribute/release.md", "website/content/contribute/standards.md",
			"website/content/docs/reference/release-lifecycle.md"}, false},
		{"access", "", "", []string{"config/rbac/controller_openbaocluster_clusterrole.yaml"}, true},
		{"mixed", "", "", []string{"internal/service/backup/naming.go", "config/policy/example.yaml"}, false},
		{"rename", "internal/service/upgrade/old.go", "", []string{"website/old.go"}, true},
		{"labels", "", "ci:backup,ci:seal", []string{"website/docs.md"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := previewRepo(t)
			remove := ""
			if tc.removed != "" {
				writeFile(t, filepath.Join(dir, tc.removed), "head\n")
				remove = "remove:" + tc.removed
			}
			base := commitFixture(t, dir)
			if tc.removed != "" {
				gitCommand(t, dir, "rm", tc.removed)
			}
			for _, name := range tc.paths {
				writeFile(t, filepath.Join(dir, name), "head\n")
			}
			head := commitFixture(t, dir)
			fork, repo := routingFalse, "owner/repo"
			if tc.fork {
				fork, repo = routingTrue, "external/repo"
			}
			got := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_FORK="+fork, "CI_PLAN_LABELS="+tc.labels)
			routes, err := runRouting(t, remove, tc.paths[0], "", eventPullRequest, tc.paths[1:]...)
			if err != nil || !maps.Equal(routes, got.Routing) {
				t.Fatalf("workflow routing mismatch: %v, %v vs %v", err, routes, got.Routing)
			}
			want, err := buildPlan(eventPullRequest, "", "owner/repo", head,
				prEvent(repo, strings.Split(tc.labels, ",")...), routes)
			if err != nil || !reflect.DeepEqual(got.Expected, want) || got.Base != base || got.Head != head {
				t.Fatalf("job expectations mismatch: %v, %+v vs %+v", err, got, want)
			}
			for job, selected := range want.Checks {
				if selected != (len(got.Reasons[job]) > 0) {
					t.Errorf("inconsistent explanation for %s", job)
				}
			}
			if !want.Checks["e2e-matrix"] {
				if len(got.Lanes) != 0 || got.Expected.Reason == "" {
					t.Fatal("missing matrix exclusion")
				}
				return
			}
			want.SHA = "tested-sha"
			expected := matrix(want)
			if len(got.Lanes) != len(expected) {
				t.Fatal("lane count mismatch")
			}
			for i, lane := range expected {
				if got.Lanes[i]["id"] != lane.ID || !slices.Equal(laneCases(got.Lanes[i]), lane.Cases) {
					t.Fatalf("scenario mismatch for %s", lane.ID)
				}
			}
		})
	}
}

func TestPreviewRejectsInvalidInputs(t *testing.T) {
	dir := previewRepo(t)
	base := commitFixture(t, dir)
	t.Chdir(dir)
	for _, args := range [][]string{
		{"--mode=unknown"}, {"--event-name=other"}, {"--base="}, {"--base=missing"},
		{"--fork=yes"}, {"--draft=yes"}, {"--labels=ci:unknown"}, {"--manual=seal"}, {"--head=" + base},
		{"--mode=committed", "--event-name=workflow_dispatch", "--base=" + base},
		{"--mode=committed", "--event-name=workflow_dispatch", "--base=", "--manual=backup,unknown"},
		{"--mode=committed", "--event-name=push", "--fork=true"},
		{"--mode=committed", "--event-name=push", "--draft=true"},
		{"--mode=committed", "--event-name=push", "--labels=ci:backup"},
		{"--mode=committed", "--event-name=schedule"}, {"--matcher=other"},
		{"--mode=committed", "--event-name=merge_group"},
	} {
		if err := preview(append([]string{"--base=" + base}, args...)); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func advisoryMatrixPath(t *testing.T) string {
	t.Helper()
	workflow := readChannelWorkflow(t, "../../../.github/workflows/ci.yml")
	for _, step := range workflow.Jobs["ci-measurement"].Steps {
		if !strings.HasPrefix(step.Uses, "actions/download-artifact@") || step.With["pattern"] != "e2e-plan" {
			continue
		}
		if step.With["name"] != "" {
			t.Fatal("the matrix download must allow runs without a matrix")
		}
		// download-artifact extracts a single pattern match directly into the configured path.
		dir, err := filepath.Rel("artifacts", step.With["path"])
		if err != nil || !filepath.IsLocal(dir) {
			t.Fatalf("invalid matrix download directory %q", step.With["path"])
		}
		return filepath.Join(dir, "matrix.json")
	}
	t.Fatal("missing optional e2e-plan download")
	return ""
}

func TestAdvisoryComparison(t *testing.T) {
	dir := previewRepo(t)
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "website/new.md"), "head\n")
	head := commitFixture(t, dir)
	gitCommand(t, dir, "checkout", "--detach", base)
	gitCommand(t, dir, "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
		"-c", "user.name=CI test", "-c", "user.email=ci@example.invalid", "merge", "--no-ff", "-m", "test", head)
	sha := gitCommand(t, dir, "rev-parse", "HEAD")
	artifacts := t.TempDir()
	write := func(name string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(artifacts, name), string(data))
	}
	matrix := advisoryMatrixPath(t)
	summary := func(plan changePlan, reused bool) {
		write("ci-measurements/summary.json", map[string]any{
			"run": map[string]int{"run_attempt": 2}, "testedSHA": sha,
			"expectedChecks": plan.Expected.Checks,
			"jobs": []map[string]any{
				{"name": "Detect Changes", "conclusion": "success"},
				{"name": "Plan E2E Matrix", "conclusion": "success", "reusedFromPreviousAttempt": reused},
			},
		})
	}
	compare := func(event string, success bool) {
		t.Helper()
		cmd := exec.Command("bash", "hack/ci/compare-plan.sh", artifacts)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GITHUB_EVENT_NAME="+event, "GITHUB_RUN_ATTEMPT=2",
			"GITHUB_EVENT_PATH="+filepath.Join(artifacts, "event.json"), "GITHUB_SHA="+sha,
			"GITHUB_REPOSITORY=owner/repo", "GITHUB_STEP_SUMMARY="+filepath.Join(artifacts, "summary.md"))
		if log, err := cmd.CombinedOutput(); (err == nil) != success {
			t.Fatalf("comparison success=%t, want %t: %v\n%s", err == nil, success, err, log)
		}
	}
	record := func(plan changePlan) {
		write("ci-routing/routing.json", plan.Routing)
		write("ci-routing/expected-checks.json", plan.Expected)
		write(matrix, map[string]any{"include": plan.Lanes})
	}
	plan := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_HEAD="+head,
		"CI_PLAN_FORK=true", "CI_PLAN_DRAFT=true", "CI_PLAN_LABELS=ci:seal")
	if plan.Expected.SHA != sha || plan.Head != head || plan.Base != base || !plan.Expected.Checks["fork-e2e"] ||
		!slices.Equal(plan.Paths, []string{"website/new.md"}) {
		t.Fatalf("incorrect merge preview: %+v", plan)
	}
	writeFile(t, filepath.Join(artifacts, "event.json"), `{"pull_request":{"draft":true,"head":{"sha":"`+head+
		`","repo":{"full_name":"external/repo"}},"base":{"sha":"`+base+`"},"labels":[{"name":"CI:seal"}]}}`)
	record(plan)
	summary(plan, false)
	compare(eventPullRequest, true)
	summary(plan, true)
	compare(eventPullRequest, false)
	// The planned results still need the plan if the timing tool wrote no summary.
	for _, name := range []string{"ci-measurements/summary.json", "change-plan/plan.json"} {
		if err := os.Remove(filepath.Join(artifacts, name)); err != nil {
			t.Fatal(err)
		}
	}
	compare(eventPullRequest, false)
	var untimed changePlan
	err := readJSON(filepath.Join(artifacts, "change-plan/plan.json"), &untimed)
	if err != nil || untimed.Expected.SHA != sha {
		t.Fatalf("no plan without timings: %v %+v", err, untimed)
	}
	summary(plan, false)
	if err := os.Remove(filepath.Join(artifacts, matrix)); err != nil {
		t.Fatal(err)
	}
	compare(eventPullRequest, false)
	image := plan.Lanes[0]["openbao_image"]
	plan.Lanes[0]["openbao_image"] = "stale-image"
	record(plan)
	compare(eventPullRequest, false)
	plan.Lanes[0]["openbao_image"] = image
	plan.Lanes[0]["expected_case_ids"] = []string{"stale-case"}
	record(plan)
	compare(eventPullRequest, false)

	manual := makePlan(t, dir, "", "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=workflow_dispatch", "CI_PLAN_MANUAL=backup")
	if !manual.Expected.Checks["repository-checks"] || !manual.Expected.E2E.Scopes["backup"] ||
		manual.Expected.Checks["docs"] || len(manual.Paths) != 0 {
		t.Fatalf("manual run used diff routing: %+v", manual)
	}
	record(manual)
	summary(manual, false)
	writeFile(t, filepath.Join(artifacts, "event.json"), `{"inputs":{"force_backup_e2e":"true","force_seal_e2e":"false"}}`)
	compare(eventWorkflowDispatch, true)
	writeFile(t, filepath.Join(artifacts, "event.json"), `{"inputs":{"expected_head_sha":"stale"}}`)
	compare(eventWorkflowDispatch, false)

	group := makePlan(t, dir, "", "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=merge_group")
	if !group.Expected.E2E.Full || !group.Expected.Checks["fork-e2e"] || !group.Expected.Checks["test-unit"] {
		t.Fatalf("a merge group does not run everything: %+v", group.Expected)
	}
	record(group)
	summary(group, false)
	compare(eventMergeGroup, true)

	plain := makePlan(t, dir, "", "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=workflow_dispatch")
	record(plain)
	summary(plain, false)
	writeFile(t, filepath.Join(artifacts, "event.json"), `{"inputs":{"force_backup_e2e":"false"}}`)
	compare(eventWorkflowDispatch, false) // Unexpected leftover matrix.
	if err := os.Remove(filepath.Join(artifacts, matrix)); err != nil {
		t.Fatal(err)
	}
	compare(eventWorkflowDispatch, true)
	writeFile(t, filepath.Join(artifacts, "ci-routing/routing.json"), "{")
	compare(eventWorkflowDispatch, false)

	// A replaced main tip can be absent from the checkout but still available by SHA.
	origin := previewRepo(t)
	writeFile(t, filepath.Join(origin, "website/old.md"), "previous tip")
	before := commitFixture(t, origin)
	gitCommand(t, dir, "remote", "add", "origin", origin)
	local := exec.Command("make", "ci-plan", "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=push", "CI_PLAN_BASE="+before)
	local.Dir = dir
	if log, err := local.CombinedOutput(); err == nil || !strings.Contains(string(log), "resolve base") {
		t.Fatalf("local preview must report the missing push base: %v\n%s", err, log)
	}
	// Both bases select docs. Only the replaced tip also contributes the removed path.
	push := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=push")
	record(push)
	summary(push, false)
	write("event.json", map[string]string{"before": before})
	compare(eventPush, true)
	var recovered changePlan
	if err := readJSON(filepath.Join(artifacts, "change-plan/plan.json"), &recovered); err != nil {
		t.Fatal(err)
	}
	if recovered.Base != before || !slices.Equal(recovered.Paths, []string{"website/new.md", "website/old.md"}) {
		t.Fatalf("wrong push diff: base %s, paths %v", recovered.Base, recovered.Paths)
	}
}

// JSON would replace the bytes of this path, so the preview cannot show it.
func TestPreviewRejectsPathsThatJSONChanges(t *testing.T) {
	t.Parallel()
	dir := previewRepo(t)
	base := commitFixture(t, dir)
	// Not every file system can hold this name.
	blob := gitCommand(t, dir, "rev-parse", "HEAD:Makefile")
	gitCommand(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",\xff.go")
	cmd := exec.Command("make", "--no-print-directory", "ci-plan", "CI_PLAN_BASE="+base)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOFLAGS_VENDOR="+trimmedBuild)
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "UTF-8") {
		t.Errorf("the preview does not reject the path: %v\n%s", err, output)
	}
}

func TestTextPreviewUsesSamePlan(t *testing.T) {
	dir := previewRepo(t)
	writeFile(t, filepath.Join(dir, "README.md"), "base")
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "website/new\n::error::$(touch unsafe).md"), "docs")
	plan := makePlan(t, dir, base)
	cmd := exec.Command("make", "--no-print-directory", "ci-plan", "CI_PLAN_BASE="+base, "CI_PLAN_FORMAT=text")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS_VENDOR="+trimmedBuild)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	view := string(output)
	for _, want := range []string{"Local input", "Duration estimates unknown",
		"docs [docs]  make docs-build", plan.Expected.Reason} {
		if want == "" || !strings.Contains(view, want) {
			t.Fatalf("missing %q in %s", want, view)
		}
	}
	for job, selected := range plan.Expected.Checks {
		if strings.Contains(view, "  "+job+" [") != selected {
			t.Errorf("wrong selection for %s", job)
		}
	}
	if strings.Contains(view, "unsafe") || strings.Contains(view, "::error::") {
		t.Fatal("untrusted path in instructions")
	}
	if _, err := tryPlan(dir, base, "CI_PLAN_FORMAT=bad"); err == nil {
		t.Fatal("invalid format accepted")
	}
}

func TestValidationAnnotations(t *testing.T) {
	workflow := readChannelWorkflow(t, "../../../"+ciWorkflow)
	for _, job := range []string{"test-unit", "test-integration", "e2e", "fork-e2e", "ci-required"} {
		steps := workflow.Jobs[job].Steps
		step := steps[len(steps)-1]
		if step.If != "failure()" || !step.Ignore || strings.Contains(step.Run, "${{") {
			t.Fatalf("%s diagnostics must be independent of validation and event payloads", job)
		}
		path := filepath.Join(t.TempDir(), "summary")
		cmd := exec.Command("bash", "-eu", "-c", step.Run)
		cmd.Env = []string{"GITHUB_JOB=" + job, "GITHUB_EVENT_NAME=push", "GITHUB_STEP_SUMMARY=" + path,
			"GITHUB_REF=evil\n::error::alert"}
		out, err := cmd.CombinedOutput()
		md, readErr := os.ReadFile(path)
		if err != nil || readErr != nil || !strings.HasPrefix(string(out), "::warning ") ||
			strings.Count(string(out), "::") != 2 || !strings.Contains(string(md), "Integration must check") {
			t.Errorf("%s annotation %q summary %q: %v %v", job, out, md, err, readErr)
		}
	}
}

func TestOnlySafeLaneFiltersBecomeCommands(t *testing.T) {
	p := changePlan{Mode: committed, TestedBase: "parent", Expected: checkPlan{SHA: "merge"},
		Lanes: []previewLane{{"label_filter": "(case:foo && !bar)"}, {"label_filter": "$(shell touch unsafe)"},
			{"label_filter": "foo' || exit 1 #"}, {"label_filter": "foo\n::error::alert"}}}
	view := p.text()
	if strings.Count(view, "make test-e2e-ci") != 1 || !strings.Contains(view, "E2E_LABEL_FILTER='(case:foo && !bar)'") ||
		!strings.Contains(view, "Committed input merge") || !strings.Contains(view, "tested merge parent") {
		t.Fatalf("unexpected commands or identity: %s", view)
	}
}

func TestTextPreviewIncludesHostedChecks(t *testing.T) {
	jobs := readChannelWorkflow(t, "../../../"+ciWorkflow).Jobs
	plan := changePlan{Expected: checkPlan{Checks: map[string]bool{
		"security": true, "repository-checks": true, "helm": true, "docs": true, "e2e-matrix": true,
	}}}
	view := plan.text()
	for _, want := range []string{"make vulncheck semgrep-ci security-scan-fs",
		"bash hack/ci/verify-openshift-helm.sh", "make verify-helm helm-test helm-e2e-smoke",
		"make verify-e2e-manifest", "make build-e2e-binaries", "clean checkout",
		"hack/docs/test-publish-gh-pages.sh", "hack/docs/test-check-published-stable.sh", "hack/docs/test-release-docs.py"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Keep the checks in workflow order. Never run these commands from the preview.
	previous := -1
	checks := 0
	for _, step := range jobs["repository-checks"].Steps {
		if step.Run == "" {
			continue
		}
		index := strings.Index(view, step.Run)
		if index <= previous {
			t.Errorf("missing or misplaced check %q", step.Run)
		}
		previous = index
		checks++
	}
	if checks != 7 {
		t.Fatalf("expected seven repository checks, got %d", checks)
	}
}
