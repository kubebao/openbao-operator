package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// targetFixture is a pull request whose target gained a docs change after the event.
type targetFixture struct {
	dir                                        string
	older, event, advanced, previousHead, head string
	unrelated                                  string
}

// Adapt the paths and jobs from run 51777514536 on #1164 at 7052442ec. GitHub tested it on a
// target two commits after the event base. Include the five component jobs now run separately.
var (
	advancedPaths = []string{
		"internal/port/workload/rolling_prefix.go", "test/unit/versionprefix/version_prefix_test.go",
	}
	advancedInstances = map[string][]string{
		"build-artifacts":     {"Build Artifacts"},
		"build-e2e-images":    {"Build E2E Images Once"},
		"changes":             {"Detect Changes"},
		"dependency-licenses": {"Dependency Licenses"},
		"e2e": {"E2E (Controller JWT Lifecycle)", "E2E (Core Lifecycle & Manager)", "E2E (Networking)",
			"E2E (Security & Tenants)"},
		"e2e-matrix":           {"Plan E2E Matrix"},
		"fuzz":                 {"Fuzz Smoke"},
		"lint":                 {"Lint"},
		"operator-upgrade-e2e": {"Operator Upgrade E2E"},
		"security":             {"Security (vulncheck + Semgrep + Trivy FS)"},
		"security-image": {"Security (Trivy built image backup-executor)", "Security (Trivy built image config-init)",
			"Security (Trivy built image manager)", "Security (Trivy built image upgrade-executor)"},
		"test-integration":  {"Envtest Integration"},
		"test-unit":         {"Unit Tests"},
		"openbao-policy-26": {"OpenBao Policy 2.6.5"},
		"openbao-policy-27": {"OpenBao Policy 2.7.4"},
		"openbao-tls-27":    {"OpenBao TLS 2.7.4"},
		"openbao-jwt-26":    {"OpenBao Controller JWT 2.6.5"},
		"openbao-jwt-27":    {"OpenBao Controller JWT 2.7.4"},
		"tidy-check":        {"Verify go.mod/go.sum"},
		"verify-fmt":        {"Verify Formatting"},
		"verify-generated":  {"Verify Generated Artifacts"},
		"verify-vendor":     {"Verify vendor/"},
	}
)

func newTargetFixture(t *testing.T) targetFixture {
	t.Helper()
	f := targetFixture{dir: previewRepo(t)}
	add := func(path string) string {
		writeFile(t, filepath.Join(f.dir, path), "changed\n")
		return commitFixture(t, f.dir)
	}
	f.older = commitFixture(t, f.dir)
	f.event = add("LICENSE")
	f.advanced = add("website/content/contribute/testing.md")
	gitCommand(t, f.dir, "checkout", "--quiet", "--detach", f.event)
	f.previousHead = add(advancedPaths[0])
	f.head = add(advancedPaths[1])
	f.unrelated = f.commit(t, f.head)
	return f
}

// commit creates a commit with the tree of source and exactly these parents.
func (f targetFixture) commit(t *testing.T, source string, parents ...string) string {
	t.Helper()
	args := []string{"-c", "commit.gpgsign=false", "-c", "user.name=CI test", "-c", "user.email=ci@example.invalid",
		"commit-tree", "-m", "fixture"}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return gitCommand(t, f.dir, append(args, source+"^{tree}")...)
}

// merge checks out the merge of the head into the target, as GitHub creates it.
func (f targetFixture) merge(t *testing.T, target string) string {
	t.Helper()
	tree := gitCommand(t, f.dir, "merge-tree", "--write-tree", target, f.head)
	sha := f.commit(t, tree, target, f.head)
	gitCommand(t, f.dir, "checkout", "--quiet", "--detach", sha)
	return sha
}

func (f targetFixture) options(fork, matcher string) []string {
	return []string{"CI_PLAN_MODE=committed", "CI_PLAN_HEAD=" + f.head, "CI_PLAN_FORK=" + fork,
		"CI_PLAN_MATCHER=" + matcher}
}

func TestPreviewKeepsRoutingWhenTheTargetAdvances(t *testing.T) {
	t.Parallel()
	f := newTargetFixture(t)
	f.merge(t, f.event)
	for _, fork := range []string{routingFalse, routingTrue} {
		for _, matcher := range []string{shellMatcher, goMatcher} {
			equal := makePlan(t, f.dir, f.event, f.options(fork, matcher)...)
			if equal.Base != f.event || equal.TestedBase != f.event {
				t.Errorf("equal bases differ: %s and %s", equal.Base, equal.TestedBase)
			}
			sha := f.merge(t, f.advanced)
			plan := makePlan(t, f.dir, f.event, f.options(fork, matcher)...)
			f.merge(t, f.event)
			if plan.Base != f.event || plan.TestedBase != f.advanced || plan.Head != f.head || plan.Expected.SHA != sha {
				t.Errorf("wrong source commits: %+v", plan)
			}
			if !slices.Equal(plan.Paths, advancedPaths) || plan.Expected.Checks["docs"] {
				t.Errorf("target-only changes affect the plan: %q", plan.Paths)
			}
			plan.Expected.SHA = equal.Expected.SHA
			if !maps.Equal(plan.Routing, equal.Routing) || !reflect.DeepEqual(plan.Expected, equal.Expected) ||
				!reflect.DeepEqual(plan.Lanes, equal.Lanes) {
				t.Errorf("fork=%s, %s matcher: the selection changed with the target", fork, matcher)
			}
		}
	}
}

func TestPreviewRejectsOtherMerges(t *testing.T) {
	f := newTargetFixture(t)
	t.Chdir(f.dir)
	for _, test := range []struct {
		name, base string
		parents    []string
		want       string
	}{
		{"older head", f.event, []string{f.advanced, f.previousHead}, "merges head " + f.previousHead},
		{"unrelated head", f.event, []string{f.advanced, f.unrelated}, "merges head " + f.unrelated},
		{"swapped parents", f.event, []string{f.head, f.advanced}, "merges head " + f.advanced},
		{"no parents", f.event, nil, "has 0 parents"},
		{"one parent", f.event, []string{f.head}, "has 1 parents"},
		{"three parents", f.event, []string{f.advanced, f.head, f.unrelated}, "has 3 parents"},
		{"older target", f.event, []string{f.older, f.head}, "does not descend from the event base " + f.event},
		{"unrelated target", f.event, []string{f.unrelated, f.head}, "does not descend from the event base " + f.event},
		{"abbreviated event base", f.event[:12], []string{f.advanced, f.head}, "event base"},
		{"missing event base", otherCommit, []string{f.advanced, f.head}, "event base"},
		{"empty event base", "", []string{f.advanced, f.head}, "event base"},
	} {
		plan := changePlan{Mode: committed, Base: test.base, Head: f.head}
		err := plan.collect(eventPullRequest, f.commit(t, f.head, test.parents...))
		if err == nil || !strings.Contains(err.Error(), test.want) || plan.TestedBase != "" || len(plan.Paths) != 0 {
			t.Errorf("%s: got %v and %+v, want %q", test.name, err, plan, test.want)
		}
	}
}

func TestComparisonAfterTheTargetAdvances(t *testing.T) {
	t.Parallel()
	f := newTargetFixture(t)
	sha := f.merge(t, f.advanced)
	payload := map[string]any{"pull_request": map[string]any{
		"base": map[string]string{"sha": f.event}, "labels": []string{},
		"head": map[string]any{"sha": f.head, "repo": map[string]string{"full_name": "owner/repo"}},
	}}
	matrix := advisoryMatrixPath(t)
	recorded := makePlan(t, f.dir, f.event, f.options(routingFalse, shellMatcher)...)
	artifacts := recordComparison(t, matrix, recorded, payload)
	if log, err := comparePlans(f.dir, artifacts, eventPullRequest, sha); err != nil {
		t.Fatalf("an advanced target fails the comparison: %v\n%s", err, log)
	}
	planPath, summaryPath := filepath.Join(artifacts, "change-plan/plan.json"), filepath.Join(artifacts, "summary.md")
	var plan changePlan
	if err := readJSON(planPath, &plan); err != nil || plan.TestedBase != f.advanced {
		t.Fatalf("the artifact lacks the tested base: %v %+v", err, plan)
	}

	// A plan that also routes the changes of the target is different. The results still have a plan to use.
	drifted := makePlan(t, f.dir, f.advanced, f.options(routingFalse, shellMatcher)...)
	if !drifted.Expected.Checks["docs"] {
		t.Fatal("the target-only change does not select docs")
	}
	other := recordComparison(t, matrix, drifted, payload)
	log, err := comparePlans(f.dir, other, eventPullRequest, sha)
	if err == nil || !strings.Contains(log, "The shell preview differs") ||
		!strings.Contains(log, "The Go preview differs") {
		t.Errorf("comparison hides a different plan: %v\n%s", err, log)
	}
	if err := readJSON(filepath.Join(other, "change-plan/plan.json"), &plan); err != nil {
		t.Errorf("a different plan removes the preview: %v", err)
	}

	// A rejected merge leaves no plan, not even from an earlier comparison.
	sha = f.commit(t, f.head, f.unrelated, f.head)
	gitCommand(t, f.dir, "checkout", "--quiet", "--detach", sha)
	log, err = comparePlans(f.dir, artifacts, eventPullRequest, sha)
	if err == nil || !strings.Contains(log, "does not descend") {
		t.Errorf("comparison accepts an unrelated target: %v\n%s", err, log)
	}
	if _, err := os.Stat(planPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed preview left a plan: %v", err)
	}
	summary, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The shell preview failed", "    tested base " + f.unrelated, f.event} {
		if !strings.Contains(string(summary), want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
}

// Make can fail before ci_checks starts. The summary then names the log, but does not copy it into Markdown.
func TestComparisonExplainsMakeFailures(t *testing.T) {
	dir := previewRepo(t)
	base := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "LICENSE"), "changed\n")
	sha := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "Makefile"), "include mk/ci.mk\n</details> **injected**\n")
	realPath, stubs := os.Getenv("PATH"), t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "make"), []byte("#!/bin/sh\nexit 3\n"), 0755); err != nil {
		t.Fatal(err)
	}
	push := `{"before":"` + base + `"}`
	pullRequest := `{"pull_request":{"base":{"sha":"` + base + `"},"labels":[{"name":"ci:seal"}],` +
		`"head":{"sha":"` + base + `","repo":{"full_name":"fork/injected"}}}}`
	for _, test := range []struct{ name, path, event, payload, log, want string }{
		{"syntax error", realPath, eventPush, push, "Makefile:2:",
			"exit status 2. See `preview.log` in the `ci-change-plan-1` artifact."},
		// The default inputs preview another change, so the hint must name every input of a pull request.
		{"empty log", stubs + ":" + realPath, eventPullRequest, pullRequest, "",
			"exit status 3 and no error output. Check out `" + sha + "` and repeat the preview with all inputs of the " +
				"original event. Use `CI_PLAN_MODE=committed` and the original `CI_PLAN_EVENT`. For a pull request, also " +
				"reuse `CI_PLAN_BASE`, `CI_PLAN_HEAD`, `CI_PLAN_FORK` and `CI_PLAN_LABELS`.\n"},
	} {
		t.Setenv("PATH", test.path)
		artifacts := t.TempDir()
		writeFile(t, filepath.Join(artifacts, "event.json"), test.payload)
		writeFile(t, filepath.Join(artifacts, "change-plan/plan.json"), "{}")
		if log, err := comparePlans(dir, artifacts, test.event, sha); err == nil {
			t.Errorf("%s: comparison accepts a failed preview:\n%s", test.name, log)
		}
		if _, err := os.Stat(filepath.Join(artifacts, "change-plan/plan.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a failed preview left a plan: %v", test.name, err)
		}
		saved, err := os.ReadFile(filepath.Join(artifacts, "change-plan/preview.log"))
		if err != nil || !strings.Contains(string(saved), test.log) || (test.log == "") != (len(saved) == 0) {
			t.Errorf("%s: unexpected log %q: %v", test.name, saved, err)
		}
		summary, err := os.ReadFile(filepath.Join(artifacts, "summary.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(summary), test.want) {
			t.Errorf("%s: summary lacks %q:\n%s", test.name, test.want, summary)
		}
		for _, value := range []string{"Makefile:2", "injected", "ci:seal", base} {
			if strings.Contains(string(summary), value) {
				t.Errorf("%s: summary copies %q from the log or the event:\n%s", test.name, value, summary)
			}
		}
	}
}

func TestAdvancedTargetExpectsEveryRecordedInstance(t *testing.T) {
	f := newTargetFixture(t)
	sha := f.merge(t, f.advanced)
	plan := makePlan(t, f.dir, f.event, f.options(routingFalse, shellMatcher)...)
	evidence, err := loadResults(examples, "", filepath.Join(examples, "event.json"), "../../../"+ciWorkflow, "")
	if err != nil {
		t.Fatal(err)
	}
	evidence.Plan, evidence.Recorded, evidence.Jobs = plan, plan.Expected, nil
	evidence.testedRun = testedRun{sha, plan.Source[0].Tree, []string{f.advanced, f.head}, f.event, 1001, 1}
	pr := &evidence.Event.PullRequest
	pr.Base.SHA, pr.Head.SHA, evidence.Run.HeadSHA = f.event, f.head, f.head
	want := []string{}
	for job, names := range advancedInstances {
		for _, name := range names {
			want = append(want, job+": "+name)
		}
	}
	for _, name := range append(slices.Clone(want), "ci-required: CI Required") {
		_, name, _ = strings.Cut(name, ": ")
		evidence.Jobs = append(evidence.Jobs, actionsJob{Name: name, Status: "completed", Conclusion: resultSuccess})
	}
	compare := func() resultRecord {
		c := comparison{resultEvidence: evidence, outcomes: map[string]string{}, record: resultRecord{Scope: "required"}}
		c.checkSource()
		c.checkJobs()
		return c.record
	}
	record := compare()
	got := make([]string, 0, len(record.Jobs))
	for _, job := range record.Jobs {
		got = append(got, job.Job+": "+job.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if len(advancedInstances) != 22 || len(want) != 28 || !slices.Equal(got, want) || len(record.Problems) != 0 {
		t.Errorf("planned instances %q, want %q, problems %q", got, want, record.Problems)
	}
	// On a partial rerun, only the affected version has a new start time.
	evidence.Attempt = 2
	old := evidence.Run.StartedAt
	fresh := old.Add(time.Hour)
	evidence.Run.StartedAt = fresh
	for i := range evidence.Jobs {
		evidence.Jobs[i].StartedAt = &old
	}
	evidence.job("OpenBao Controller JWT 2.6.5").StartedAt = &fresh
	rerun := compare()
	if len(rerun.Inherited) != len(want) || slices.Contains(rerun.Inherited, `job "OpenBao Controller JWT 2.6.5"`) ||
		!slices.Contains(rerun.Inherited, `job "OpenBao Controller JWT 2.7.4"`) {
		t.Errorf("wrong inherited jobs: %v", rerun.Inherited)
	}
	evidence.dropJob("E2E (Networking)")
	evidence.job("Unit Tests").Conclusion = jobCancelled
	if problems := compare().Problems; !slices.Equal(problems, []string{
		`job "E2E (Networking)": missing`, `job "Unit Tests": cancelled`}) {
		t.Errorf("unexpected problems %q", problems)
	}
}
