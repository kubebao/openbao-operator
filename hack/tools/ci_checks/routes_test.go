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
		"config/rbac/a\nb.yaml":             "chart e2e e2e_hardened go_quality go_tests security_scan",
		"config/rbac/\xff.yaml":             "chart e2e e2e_hardened go_quality go_tests security_scan",
		"test/e2e/Upgrade_a\nb_test.go":     "e2e e2e_upgrade go_quality",
		"test/e2e/Upgrade_nested/b_test.go": "e2e go_quality",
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
		if shell, err := selectorRouting(t.TempDir(), []string{path}); err != nil || !maps.Equal(shell, routes) {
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

// Group tracked files by their Go routes. The shell must select the same routes for each group,
// so a rule changed in only one matcher fails here.
func TestMatchersAgreeOnTrackedFiles(t *testing.T) {
	t.Chdir(repoRoot)
	tracked, err := gitOutput("ls-files", "-z", "--", ".", ":!vendor")
	if err != nil {
		t.Fatal(err)
	}
	matchers, err := loadRoutes(".")
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]string{}
	for _, path := range strings.Split(strings.TrimSuffix(tracked, "\x00"), "\x00") {
		routes, _ := matchers.route([]string{path})
		key := selectedRoutes(routes)
		groups[key] = append(groups[key], path)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for want, paths := range groups {
		dir := t.TempDir()
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			routes, err := selectorRouting(dir, paths)
			if got := selectedRoutes(routes); err != nil || got != want {
				t.Errorf("shell selected %q (%v), Go selected %q for %q", got, err, want, paths[:min(len(paths), 5)])
			}
		})
	}
	wg.Wait()
}

func TestRoutePathsRejectsIncompleteRules(t *testing.T) {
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
		{name: "pilot tooling", paths: tooling, jobs: "e2e lint security operator-upgrade-e2e", lanes: 14},
		{name: "pilot pair", paths: slices.Concat(releaseDocs, tooling), jobs: "docs e2e lint security", lanes: 14},
		{name: "pilot pair reversed", paths: slices.Concat(tooling, releaseDocs), jobs: "docs e2e lint", lanes: 14},
		{name: "backport automation", paths: backport, jobs: "docs e2e workflow-lint", lanes: 4},
		{name: "archive automation", paths: archive, jobs: "docs e2e workflow-lint", lanes: 4},
		{name: "release only", paths: release, jobs: "docs helm operator-upgrade-e2e"},
		{name: "release and runtime", paths: slices.Concat(release, runtime), jobs: "docs helm e2e test-unit", lanes: 10},
		{name: "runtime fork", paths: runtime, fork: true, jobs: "fork-e2e build-e2e-image-artifacts", lanes: 10},
		{name: "rename", paths: []string{"internal/service/upgrade/old.go", "website/old.go"}, jobs: "docs e2e", lanes: 10},
		{name: "seal images", paths: []string{"test/e2e/images/pykmip-server/Dockerfile"}, jobs: "e2e security", lanes: 5},
		{name: "supplemental labels", paths: releaseDocs, labels: "ci:backup,ci:hardened", jobs: "docs e2e", lanes: 3},
		{name: "full label", paths: releaseDocs, labels: "ci:full-e2e", fork: true, jobs: "docs fork-e2e", lanes: 14},
		{name: "unknown impact", paths: []string{"new-component/main.rs"}},
		{name: "push", event: eventPush, paths: releaseDocs, jobs: "docs e2e security test-unit", lanes: 14},
		{name: "manual", event: eventWorkflowDispatch, manual: "backup,seal", jobs: "api-contract e2e", lanes: 3},
		{name: "manual without requests", event: eventWorkflowDispatch, jobs: "api-contract"},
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
					"load_upgrade_executor_image", "network_profile"} {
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
			plans[i] = changePlan{Version: 1, Mode: committed, Matcher: matcher, Paths: test.paths, Fork: test.fork}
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
	commitFixture(t, dir)
	recorded := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=push")
	if recorded.Routing["e2e_upgrade"] != routingFalse {
		t.Fatal("fixture still selects upgrade tests")
	}
	artifacts := recordComparison(t, recorded, map[string]string{"before": base})
	log, err := comparePlans(dir, artifacts, eventPush, recorded.Expected.SHA)
	if err == nil || !strings.Contains(log, `+    "e2e_upgrade": "true"`) {
		t.Fatalf("comparison accepted a selector that lost upgrade coverage: %v\n%s", err, log)
	}
}

// recordComparison stores the artifacts that a successful CI attempt supplies.
func recordComparison(t *testing.T, plan changePlan, event any) string {
	t.Helper()
	artifacts := t.TempDir()
	for name, value := range map[string]any{
		"event.json":                      event,
		"ci-routing/routing.json":         plan.Routing,
		"ci-routing/expected-checks.json": plan.Expected,
		advisoryMatrixPath(t):             map[string]any{"include": plan.Lanes},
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
		if err := os.Remove(filepath.Join(artifacts, advisoryMatrixPath(t))); err != nil {
			t.Fatal(err)
		}
	}
	return artifacts
}

func comparePlans(dir, artifacts, event, sha string) (string, error) {
	cmd := exec.Command("bash", "hack/ci/compare-plan.sh", artifacts)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GITHUB_EVENT_NAME="+event, "GITHUB_RUN_ATTEMPT=1",
		"GITHUB_EVENT_PATH="+filepath.Join(artifacts, "event.json"), "GITHUB_SHA="+sha,
		"GITHUB_REPOSITORY=owner/repo", "GITHUB_STEP_SUMMARY="+filepath.Join(artifacts, "summary.md"))
	log, err := cmd.CombinedOutput()
	return string(log), err
}

// The Go matcher is advisory. If it fails, the shell plan stays available and the comparison reports the failure.
func TestShellPlanSurvivesGoMatcherFailure(t *testing.T) {
	dir := previewRepo(t)
	copySelector(t, dir)
	base := commitFixture(t, dir)
	// Valid for grep, unsupported by Go.
	writeFile(t, filepath.Join(dir, sealPaths), `^(x)\1$`+"\n")
	writeFile(t, filepath.Join(dir, "website/new.md"), "head\n")
	commitFixture(t, dir)
	plan := makePlan(t, dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_EVENT=push")
	if plan.Matcher != shellMatcher || !plan.Expected.Checks["docs"] {
		t.Fatalf("incorrect fallback plan: %+v", plan)
	}
	artifacts := recordComparison(t, plan, map[string]string{"before": base})
	log, err := comparePlans(dir, artifacts, eventPush, plan.Expected.SHA)
	if err == nil || !strings.Contains(log, "compile e2e_seal routing") || strings.Contains(log, "+++") {
		t.Fatalf("comparison hid a failed Go matcher or lost the shell result: %v\n%s", err, log)
	}
	// A failed Go plan must not hide a shell difference.
	writeFile(t, filepath.Join(artifacts, "ci-routing/routing.json"), "{}")
	log, err = comparePlans(dir, artifacts, eventPush, plan.Expected.SHA)
	if err == nil || !strings.Contains(log, "+++") {
		t.Fatalf("comparison lost the shell difference: %v\n%s", err, log)
	}
}
