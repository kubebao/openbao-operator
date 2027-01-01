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
	"sync"
	"testing"
)

const repoRoot = "../../.."

// GNU grep -z treats a newline as path content and matches bytes in the C locale. BSD grep does not.
func TestRoutePathsMatchesUnusualNames(t *testing.T) {
	version, _ := exec.Command("grep", "--version").Output()
	gnu := strings.Contains(string(version), "GNU grep)")
	t.Chdir(repoRoot)
	for path, want := range map[string]string{
		"config/rbac/a\nb.yaml":             "chart dependency_licenses e2e e2e_hardened go_quality go_tests security_scan",
		"config/rbac/\xff.yaml":             "chart dependency_licenses e2e e2e_hardened go_quality go_tests security_scan",
		"test/e2e/Upgrade_a\nb_test.go":     "e2e e2e_upgrade go_quality",
		"test/e2e/Upgrade_nested/b_test.go": "e2e go_quality",
		".semgrep/tests/a\nb.go":            "security_scan",
		".semgrep/tests\n/b.go":             "dependency_licenses security_scan",
		"notes\nREADME.md":                  "",
		"devenv.nix\nnotes":                 "",
	} {
		routes, unrouted, err := routePaths(".", []string{path})
		if err != nil {
			t.Fatal(err)
		}
		if got := selectedRoutes(routes); got != want || (len(unrouted) == 1) != (want == "") {
			t.Errorf("%q selected %q, want %q; unrouted %q", path, got, want, unrouted)
		}
		if !gnu {
			continue
		}
		if shell, err := selectorRouting(".", []string{path}); err != nil || !maps.Equal(shell, routes) {
			t.Errorf("%q: shell selected %q, %v", path, selectedRoutes(shell), err)
		}
	}
}

func selectedRoutes(routes map[string]string) string {
	var selected []string
	for key, value := range routes {
		if value == routingTrue {
			selected = append(selected, key)
		}
	}
	slices.Sort(selected)
	return strings.Join(selected, " ")
}

// shellRoutesByFile runs the selector once per path without starting grep for every pattern. $0 names the path list.
// Bash applies the same extended regular expressions. The Git fixtures cover the selector with grep.
const shellRoutesByFile = `set -euo pipefail
export LC_ALL=C
grep() {
  [[ "$1" == -zE ]] || exit 2
  if [[ "$2" == -f ]]; then
    local pattern
    while IFS= read -r pattern; do [[ "$path" =~ $pattern ]] && return 0; done < "$3"
    return 1
  fi
  [[ "$path" =~ $2 ]]
}
while IFS= read -r -d '' path; do
  printf '%s\0' "$path" > "$0"
  routes="$(source hack/ci/route-paths.sh "$0")"
  printf '%s\0' "$routes"
done`

// mismatchedFiles returns the paths for which the selector below root and the Go matcher differ.
func mismatchedFiles(t *testing.T, root string, paths []string) []string {
	t.Helper()
	matchers, err := loadRoutes(root)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var mismatches []string
	for chunk := range slices.Chunk(paths, len(paths)/4+1) {
		list := filepath.Join(t.TempDir(), "paths")
		wg.Go(func() {
			cmd := exec.Command("bash", "-c", shellRoutesByFile, list)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(strings.Join(chunk, "\x00") + "\x00")
			output, err := cmd.Output()
			results := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(results) != len(chunk) {
				t.Errorf("selector returned %d results for %d paths: %v", len(results), len(chunk), err)
				return
			}
			for i, path := range chunk {
				shell := map[string]string{}
				for _, line := range strings.Split(results[i], "\n") {
					key, value, _ := strings.Cut(line, "=")
					shell[key] = value
				}
				if routes, _ := matchers.route([]string{path}); !maps.Equal(routes, shell) {
					mismatches = append(mismatches, path)
				}
			}
		})
	}
	wg.Wait()
	return mismatches
}

func TestMatchersAgreeOnEveryTrackedFile(t *testing.T) {
	t.Parallel()
	paths := gitPaths(t, repoRoot, "ls-files", "-z", "--", ".", ":!vendor")
	if mismatches := mismatchedFiles(t, repoRoot, paths); len(mismatches) != 0 {
		t.Errorf("shell and Go matchers differ for %q", mismatches)
	}

	// Other documentation must not hide one file that only the shell stops selecting.
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "hack/ci"), os.DirFS(filepath.Join(repoRoot, "hack/ci"))); err != nil {
		t.Fatal(err)
	}
	selector := filepath.Join(root, "hack/ci/route-paths.sh")
	data, err := os.ReadFile(selector)
	if err != nil {
		t.Fatal(err)
	}
	const rule = `hugo-version$|website/|release-notes/`
	if strings.Count(string(data), rule) != 1 {
		t.Fatal("expected one documentation rule")
	}
	writeFile(t, selector, strings.Replace(string(data), rule, `hugo-version$|website/content/docs/|release-notes/`, 1))
	docs := []string{"website/content/docs/_index.md", "website/content/contribute/ci.md", "README.md"}
	if got := mismatchedFiles(t, root, docs); !slices.Equal(got, docs[1:2]) {
		t.Errorf("lost documentation route reported for %q, want %q", got, docs[1:2])
	}
}

func TestRoutePathsRejectsIncompleteRules(t *testing.T) {
	t.Parallel()
	for name, pattern := range map[string]string{"empty line": "^a$\n\n", "unsupported pattern": `(a)\1` + "\n"} {
		root := t.TempDir()
		if err := os.CopyFS(filepath.Join(root, "hack/ci"), os.DirFS(filepath.Join(repoRoot, "hack/ci"))); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, sealPaths), pattern)
		if _, _, err := routePaths(root, nil); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, _, err := routePaths(t.TempDir(), nil); err == nil {
		t.Error("accepted missing pattern files")
	}
}

// Replay the paths from merged changes in memory. The fixture repository links to this checkout,
// so writing them there would change the source tree.
func TestMatchersProduceTheSamePlan(t *testing.T) {
	releaseDocs := []string{".github/pull_request_template.md", "SECURITY.md", "website/content/contribute/release.md",
		"website/content/contribute/standards.md", "website/content/docs/reference/release-lifecycle.md"}
	tooling := []string{".github/workflows/ci.yml", "hack/tools/ci_checks/main.go",
		"hack/tools/ci_checks/routing_test.go", "hack/tools/e2e_plan/selection_test.go"}
	backport := []string{".github/workflows/prepare-backport.yml", "hack/ci/prepare_backport.py",
		"hack/ci/test-backport.py", "hack/ci/test-release-automation.sh", "website/content/contribute/release.md"}
	archive := []string{"CHANGELOG.md", "hack/ci/release-please/prepare.test.cjs",
		"hack/ci/run-release-please-exact.js", "website/content/contribute/release.md"}
	runtime := []string{"internal/service/upgrade/manager.go"}
	release := []string{"CHANGELOG.md", ".release-please-manifest.json", "charts/openbao-operator/Chart.yaml",
		"release-notes/0.8.0.md"}
	tests := []replayCase{
		{name: "pilot documentation", paths: releaseDocs, jobs: "docs"},
		{name: "pilot tooling", paths: tooling, jobs: "e2e lint security operator-upgrade-e2e", lanes: 8},
		{name: "pilot pair", paths: slices.Concat(releaseDocs, tooling), jobs: "docs e2e lint security", lanes: 8},
		{name: "pilot pair reversed", paths: slices.Concat(tooling, releaseDocs), jobs: "docs e2e lint", lanes: 8},
		{name: "backport automation", paths: backport, jobs: "docs e2e workflow-lint", lanes: 3},
		{name: "archive automation", paths: archive, jobs: "docs e2e workflow-lint", lanes: 3},
		{name: "release only", paths: release, jobs: "docs helm operator-upgrade-e2e"},
		{name: "release and runtime", paths: slices.Concat(release, runtime), jobs: "docs helm e2e test-unit", lanes: 4},
		{name: "runtime fork", paths: runtime, fork: true, jobs: "fork-e2e build-e2e-image-artifacts", lanes: 4},
		{name: "rename", paths: []string{"internal/service/upgrade/old.go", "website/old.go"}, jobs: "docs e2e", lanes: 4},
		{name: "seal images", paths: []string{"test/e2e/images/pykmip-server/Dockerfile"}, jobs: "e2e security", lanes: 4},
		{name: "supplemental labels", paths: releaseDocs, labels: "ci:backup,ci:hardened", jobs: "docs e2e", lanes: 3},
		{name: "full label", paths: releaseDocs, labels: "ci:full-e2e", fork: true, jobs: "docs fork-e2e", lanes: 9},
		{name: "unknown impact", paths: []string{"new-component/main.rs"}},
		{name: "push", event: eventPush, paths: releaseDocs, jobs: "docs e2e security test-unit", lanes: 8},
		{name: "merge group", event: eventMergeGroup, jobs: "docs fork-e2e fuzz security test-unit", lanes: 8},
		{name: "manual", event: eventWorkflowDispatch, manual: "backup,seal", jobs: "repository-checks e2e", lanes: 3},
		{name: "manual without requests", event: eventWorkflowDispatch, jobs: "repository-checks"},
	}
	t.Chdir(repoRoot)
	shellPlans, goPlans := replayPlans(t, tests, shellMatcher), replayPlans(t, tests, goMatcher)
	for i, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shell, got := shellPlans[i], goPlans[i]
			if test.name == "unknown impact" && !slices.Equal(got.Unrouted, test.paths) {
				t.Errorf("unknown impact is not reported: %q", got.Unrouted)
			}
			shell.Matcher, shell.Unrouted = got.Matcher, got.Unrouted
			if !reflect.DeepEqual(got, shell) {
				t.Errorf("plans differ\nGo:    %+v\nshell: %+v", got, shell)
			}
			if len(got.Lanes) != test.lanes || (test.lanes == 0) != (got.Expected.Reason != "") {
				t.Errorf("planned %d lanes, want %d; exclusion %q", len(got.Lanes), test.lanes, got.Expected.Reason)
			}
			for _, job := range strings.Fields(test.jobs) {
				if !got.Expected.Checks[job] {
					t.Errorf("%s is not required", job)
				}
			}
			for _, lane := range got.Lanes {
				for _, key := range []string{"k8s", "kind_node_image", "openbao_image", "load_backup_executor_image",
					"network_profile"} {
					if _, exists := lane[key]; !exists {
						t.Errorf("lane %v lacks %s", lane["id"], key)
					}
				}
			}
		})
	}
}

type replayCase struct {
	name, event, labels, manual string
	paths                       []string
	fork                        bool
	jobs                        string
	lanes                       int
}

func replayPlans(t *testing.T, tests []replayCase, matcher string) []changePlan {
	t.Helper()
	plans := make([]changePlan, len(tests))
	errs := make([]error, len(tests))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, test := range tests {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			event := test.event
			if event == "" {
				event = eventPullRequest
			}
			plans[i] = changePlan{Version: 1, Mode: committed, Matcher: matcher, Paths: test.paths, Fork: test.fork,
				BaseRef: releaseRef}
			if err := plans[i].plan(event, "tested-sha", test.labels, test.manual); err != nil {
				errs[i] = fmt.Errorf("%s with %s: %w", test.name, matcher, err)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return plans
}

// copySelector replaces the shared hack/ci link so a fixture can change its own selector.
func copySelector(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "hack/ci")
	source, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(path, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
}

func TestComparisonDetectsLostSelectorRule(t *testing.T) {
	t.Parallel()
	const rule, path = "internal/service/upgrade/|", "internal/service/upgrade/manager.go"
	dir := previewRepo(t)
	copySelector(t, dir)
	selector := filepath.Join(dir, "hack/ci/route-paths.sh")
	data, err := os.ReadFile(selector)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), rule) != 1 {
		t.Fatal("expected one upgrade service rule")
	}
	writeFile(t, selector, strings.Replace(string(data), rule, "", 1))
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, path), "head\n")
	head := commitFixture(t, dir)
	mergeFixture(t, dir, base, head)
	recorded := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_HEAD="+head)
	if recorded.Routing["e2e_upgrade"] != routingFalse {
		t.Fatal("fixture still selects upgrade tests")
	}
	artifacts := recordComparison(t, advisoryMatrixPath(t), recorded, mergeEvent(base, head))
	log, err := comparePlans(dir, artifacts, eventPullRequest, recorded.Expected.SHA)
	if err == nil || !strings.Contains(log, `+    "e2e_upgrade": "true"`) {
		t.Fatalf("comparison accepted a selector that lost upgrade coverage: %v\n%s", err, log)
	}
}

// mergeFixture tests the pull request head as GitHub does, in a merge with its base.
func mergeFixture(t *testing.T, dir, base, head string) string {
	t.Helper()
	gitCommand(t, dir, "checkout", "--quiet", "--detach", base)
	gitCommand(t, dir, "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "-c", "user.name=CI test",
		"-c", "user.email=ci@example.invalid", "merge", "--quiet", "--no-ff", "-m", "test", head)
	return gitCommand(t, dir, "rev-parse", "HEAD")
}

func mergeEvent(base, head string) any {
	return map[string]any{"pull_request": map[string]any{
		"base": map[string]string{"ref": releaseRef, "sha": base}, "labels": []string{},
		"head": map[string]any{"sha": head, "repo": map[string]string{"full_name": "owner/repo"}},
	}}
}

// recordComparison stores the artifacts that a successful CI attempt supplies.
func recordComparison(t *testing.T, matrix string, plan changePlan, event any) string {
	t.Helper()
	artifacts := t.TempDir()
	for name, value := range map[string]any{
		"event.json":                      event,
		"ci-routing/routing.json":         plan.Routing,
		"ci-routing/expected-checks.json": plan.Expected,
		matrix:                            map[string]any{"include": plan.Lanes},
		"ci-measurements/summary.json": map[string]any{
			"run": map[string]int{"run_attempt": 1}, "testedSHA": plan.Expected.SHA,
			"expectedChecks": plan.Expected.Checks,
			"jobs": []map[string]string{
				{"name": "Detect Changes", "conclusion": "success"},
				{"name": "Plan E2E Matrix", "conclusion": "success"},
			},
		},
	} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(artifacts, name), string(data))
	}
	if len(plan.Lanes) == 0 {
		if err := os.Remove(filepath.Join(artifacts, matrix)); err != nil {
			t.Fatal(err)
		}
	}
	return artifacts
}

func comparePlans(dir, artifacts, event, sha string) (string, error) {
	cmd := exec.Command("bash", "hack/ci/compare-plan.sh", artifacts)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS_VENDOR="+trimmedBuild, "GITHUB_EVENT_NAME="+event, "GITHUB_RUN_ATTEMPT=1",
		"GITHUB_EVENT_PATH="+filepath.Join(artifacts, "event.json"), "GITHUB_SHA="+sha,
		"GITHUB_REPOSITORY=owner/repo", "GITHUB_STEP_SUMMARY="+filepath.Join(artifacts, "summary.md"))
	log, err := cmd.CombinedOutput()
	return string(log), err
}

// The Go matcher is advisory. If it fails, the shell plan stays available and the comparison reports the failure.
func TestShellPlanSurvivesGoMatcherFailure(t *testing.T) {
	t.Parallel()
	dir := previewRepo(t)
	copySelector(t, dir)
	base := commitFixture(t, dir)
	// Valid for grep, unsupported by Go.
	writeFile(t, filepath.Join(dir, sealPaths), `^(x)\1$`+"\n")
	writeFile(t, filepath.Join(dir, "website/new.md"), "head\n")
	head := commitFixture(t, dir)
	mergeFixture(t, dir, base, head)
	plan := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_HEAD="+head)
	if plan.Matcher != shellMatcher || !plan.Expected.Checks["docs"] {
		t.Fatalf("incorrect fallback plan: %+v", plan)
	}
	artifacts := recordComparison(t, advisoryMatrixPath(t), plan, mergeEvent(base, head))
	log, err := comparePlans(dir, artifacts, eventPullRequest, plan.Expected.SHA)
	if err == nil || !strings.Contains(log, "compile e2e_seal routing") || strings.Contains(log, "+++") {
		t.Fatalf("comparison hid a failed Go matcher or lost the shell result: %v\n%s", err, log)
	}
	// A failed Go plan must not hide a shell difference.
	writeFile(t, filepath.Join(artifacts, "ci-routing/routing.json"), "{}")
	log, err = comparePlans(dir, artifacts, eventPullRequest, plan.Expected.SHA)
	if err == nil || !strings.Contains(log, "+++") {
		t.Fatalf("comparison lost the shell difference: %v\n%s", err, log)
	}
}
