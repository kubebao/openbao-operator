package main

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const upgradePath = "internal/service/upgrade/new.go"

// queueFixture builds three pull requests and the linear commits that a squash queue creates for them.
// The second member reverts the first. The event base already contains the first member.
func queueFixture(t *testing.T) (string, mergeGroup) {
	t.Helper()
	dir := previewRepo(t)
	target := commitFixture(t, dir)
	group := mergeGroup{Target: target}
	pullRequest := func(base string, change func()) string {
		gitCommand(t, dir, "checkout", "--quiet", "--detach", base)
		change()
		return commitFixture(t, dir)
	}
	add := func(path string) func() {
		return func() { writeFile(t, filepath.Join(dir, path), "head\n") }
	}
	join := func(number int, head string, fork bool, requests ...string) {
		gitCommand(t, dir, "checkout", "--quiet", "--detach", group.tip())
		// Apply the change from the pull request to the current group.
		start := gitCommand(t, dir, "merge-base", target, head)
		if len(group.Members) > 0 {
			start = gitCommand(t, dir, "merge-base", group.Members[len(group.Members)-1].Head, head)
		}
		for _, line := range strings.Split(gitCommand(t, dir, "diff", "--no-renames", "--name-status", start, head), "\n") {
			status, path, _ := strings.Cut(line, "\t")
			if status == "D" {
				gitCommand(t, dir, "rm", "--quiet", path)
			} else {
				gitCommand(t, dir, "checkout", head, "--", path)
			}
		}
		member := groupMember{number, head, commitFixture(t, dir), &fork, append([]string{}, requests...)}
		group.Members = append(group.Members, member)
	}
	first := pullRequest(target, add(upgradePath))
	join(11, first, false)
	second := pullRequest(first, func() {
		gitCommand(t, dir, "rm", "--quiet", upgradePath)
		add("website/docs.md")()
	})
	join(12, second, false, "CI:backup")
	third := pullRequest(target, add("website/other.md"))
	join(13, third, true, "ci:seal", "ci:backup")
	group.Base, group.Head = group.Members[0].Commit, group.tip()
	return dir, group
}

func (g *mergeGroup) tip() string {
	if len(g.Members) == 0 {
		return g.Target
	}
	return g.Members[len(g.Members)-1].Commit
}

func planGroup(t *testing.T, target string, group mergeGroup, matcher string) (changePlan, error) {
	t.Helper()
	data, err := json.Marshal(group)
	if err != nil {
		t.Fatal(err)
	}
	return planGroupFile(t, string(data), target, matcher)
}

func planGroupFile(t *testing.T, data, target, matcher string) (changePlan, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "group.json")
	writeFile(t, path, data)
	plan := changePlan{Version: 1, Mode: committed, Matcher: matcher, Base: target}
	err := plan.build(eventMergeGroup, "", "", path)
	return plan, err
}

func TestGroupPlanIncludesEveryMember(t *testing.T) {
	dir, group := queueFixture(t)
	t.Chdir(dir)
	diff := gitCommand(t, dir, "diff", "--name-only", group.Target, group.Head)
	if diff != "website/docs.md\nwebsite/other.md" {
		t.Fatalf("fixture must hide the reverted upgrade from the cumulative diff: %s", diff)
	}
	shell, err := planGroup(t, group.Target, group, shellMatcher)
	if err != nil {
		t.Fatal(err)
	}
	got, err := planGroup(t, group.Target, group, goMatcher)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Paths, []string{upgradePath, "website/docs.md", "website/other.md"}) {
		t.Errorf("incomplete paths: %q", got.Paths)
	}
	checks := got.Expected.Checks
	if got.Expected.Event != eventMergeGroup || got.Expected.SHA != group.Head || got.Base != group.Target ||
		!checks["docs"] || !checks["test-unit"] || !checks["fork-e2e"] || checks["build-e2e-images"] {
		t.Errorf("incorrect group expectations: %+v", got.Expected)
	}
	want := map[string]bool{"always": true, "backup": true, "upgrade": true, "hardened": false, "seal": true}
	if !maps.Equal(got.Expected.E2E.Scopes, want) || !slices.Equal(got.Reasons[changesJob], []string{eventMergeGroup}) {
		t.Errorf("scopes %v, want %v; reasons %v", got.Expected.E2E.Scopes, want, got.Reasons[changesJob])
	}
	shell.Matcher = got.Matcher
	if !reflect.DeepEqual(got, shell) {
		t.Errorf("group plans differ\nGo:    %+v\nshell: %+v", got, shell)
	}
	// The event alone cannot plan a group. It does not name the members.
	if _, err := buildPlan(eventMergeGroup, mainRef, "owner/repo", group.Head, eventPayload{}, got.Routing); err == nil {
		t.Error("CI plan accepted merge_group")
	}
}

func TestGroupPlanBroadensUnknownImpact(t *testing.T) {
	dir := previewRepo(t)
	target := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "new-component/main.rs"), "head\n")
	head := commitFixture(t, dir)
	t.Chdir(dir)
	fork := false
	group := mergeGroup{target, target, head, []groupMember{{21, head, head, &fork, []string{}}}}
	for _, matcher := range []string{shellMatcher, goMatcher} {
		plan, err := planGroup(t, target, group, matcher)
		if err != nil {
			t.Fatal(err)
		}
		if !plan.Expected.E2E.Full || !slices.Equal(plan.Unrouted, []string{"new-component/main.rs"}) {
			t.Errorf("%s: unknown impact stayed narrow: %+v", matcher, plan.Expected)
		}
		for job, required := range plan.Expected.Checks {
			registry := job == "e2e" || job == "operator-upgrade-e2e" || job == "build-e2e-images"
			if required == registry {
				t.Errorf("%s: %s required = %t", matcher, job, required)
			}
		}
	}
}

// Git does not require UTF-8. Only the JSON preview must reject such a path, also if a later member removes it.
func TestGroupPlanKeepsTheBytesOfEachPath(t *testing.T) {
	const path = "config/rbac/\xff.yaml"
	dir := previewRepo(t)
	target := commitFixture(t, dir)
	// Not every file system can hold this name, so only the first commit contains it.
	blob := gitCommand(t, dir, "rev-parse", "HEAD:Makefile")
	gitCommand(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path)
	first := commitIndex(t, dir)
	gitCommand(t, dir, "rm", "--quiet", "--cached", path)
	writeFile(t, filepath.Join(dir, "website/docs.md"), "head\n")
	second := commitFixture(t, dir)
	t.Chdir(dir)
	fork := false
	group := mergeGroup{target, first, second, []groupMember{
		{21, first, first, &fork, []string{}}, {22, second, second, &fork, []string{}},
	}}
	for _, matcher := range []string{shellMatcher, goMatcher} {
		if _, err := planGroup(t, target, group, matcher); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("%s: the preview does not reject the path: %v", matcher, err)
		}
	}
	artifacts := t.TempDir()
	file := func(name string) string { return filepath.Join(artifacts, name) }
	event := map[string]any{"merge_group": map[string]string{"base_sha": first, "head_sha": second}}
	if err := errors.Join(writeJSON(file("group.json"), group), writeJSON(file("event.json"), event)); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"plan", "--event", file("event.json"), "--event-name", eventMergeGroup,
		"--repository", "owner/repo", "--sha", second, "--routing", file("routing.json"),
		"--changed-paths", file("changed-paths"), "--plan", file("plan.json"),
		"--group", file("group.json"), "--target", target}); err != nil {
		t.Fatal(err)
	}
	var routing map[string]string
	if err := readJSON(file("routing.json"), &routing); err != nil {
		t.Fatal(err)
	}
	if routing["chart"] != routingTrue || routing["docs"] != routingTrue || routing["fuzz"] != routingFalse {
		t.Errorf("incorrect routing: %v", routing)
	}
	paths, err := os.ReadFile(file("changed-paths"))
	if want := path + "\x00website/docs.md\x00"; err != nil || string(paths) != want {
		t.Errorf("changed paths %q, want %q: %v", paths, want, err)
	}
}

func TestGroupPlanRejectsIncompleteMembership(t *testing.T) {
	dir, valid := queueFixture(t)
	t.Chdir(dir)
	const (
		membership = "members must list every commit"
		incomplete = "is repeated or lacks"
		revision   = "full commit SHA"
	)
	for _, test := range []struct {
		name, want string
		change     func(*mergeGroup)
	}{
		{"no members", membership, func(g *mergeGroup) { g.Members = nil }},
		{"missing predecessor", membership, func(g *mergeGroup) { g.Members = g.Members[1:] }},
		{"target is a predecessor", "original target commit", func(g *mergeGroup) {
			g.Target, g.Members = g.Members[0].Commit, g.Members[1:]
		}},
		{"missing middle member", membership, func(g *mergeGroup) { g.Members = slices.Delete(g.Members, 1, 2) }},
		{"missing last member", membership, func(g *mergeGroup) { g.Members = g.Members[:2] }},
		{"reordered members", membership, func(g *mergeGroup) { slices.Reverse(g.Members) }},
		{"repeated number", incomplete, func(g *mergeGroup) { g.Members[1].Number = g.Members[0].Number }},
		{"missing number", incomplete, func(g *mergeGroup) { g.Members[1].Number = 0 }},
		{"missing requests", incomplete, func(g *mergeGroup) { g.Members[1].Requests = nil }},
		{"missing fork status", incomplete, func(g *mergeGroup) { g.Members[2].Fork = nil }},
		{"unknown request", "unknown CI request", func(g *mergeGroup) { g.Members[1].Requests = []string{"ci:unknown"} }},
		{"empty request", "unknown CI request", func(g *mergeGroup) {
			g.Members[0].Requests, g.Members[1].Requests, g.Members[2].Requests = []string{""}, []string{}, []string{}
		}},
		{"joined requests", "unknown CI request", func(g *mergeGroup) {
			g.Members[1].Requests = []string{"ci:backup,ci:seal"}
		}},
		{"unavailable head", revision, func(g *mergeGroup) { g.Members[1].Head = strings.Repeat("f", 40) }},
		{"symbolic head", revision, func(g *mergeGroup) { g.Members[1].Head = "HEAD" }},
		{"untested head", "tested commit", func(g *mergeGroup) {
			g.Head, g.Members = g.Members[1].Commit, g.Members[:2]
		}},
		{"event base is head", "event base", func(g *mergeGroup) { g.Base = g.Head }},
		{"unrelated base", "event base", func(g *mergeGroup) { g.Base = g.Members[2].Head }},
	} {
		group := valid
		group.Members = slices.Clone(valid.Members)
		test.change(&group)
		if _, err := planGroup(t, valid.Target, group, goMatcher); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want an error containing %q", test.name, err, test.want)
		}
	}
	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]string{
		"truncated group": string(data[:len(data)-1]),
		"unknown field":   strings.Replace(string(data), `"target"`, `"extra":1,"target"`, 1),
		"second group":    string(data) + "\n" + string(data) + "\n",
		"trailing text":   string(data) + "\nx",
	} {
		if _, err := planGroupFile(t, input, valid.Target, goMatcher); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := planGroupFile(t, string(data)+" \n\t\n", valid.Target, goMatcher); err != nil {
		t.Errorf("rejected trailing whitespace: %v", err)
	}
	// After the target branch advances to the first member, its name resolves to the event base.
	gitCommand(t, dir, "branch", "advanced", valid.Base)
	short := valid
	short.Target, short.Members = valid.Base, valid.Members[1:]
	for _, base := range []string{"advanced", "missing", valid.Target[:12], valid.Target} {
		if _, err := planGroup(t, base, short, goMatcher); err == nil ||
			!strings.Contains(err.Error(), "original target commit") {
			t.Errorf("omitted predecessor with base %s: %v", base, err)
		}
	}
	if _, err := planGroup(t, "advanced", valid, goMatcher); err == nil {
		t.Error("accepted a branch name as the original target")
	}
	if _, err := planGroup(t, valid.Target, valid, goMatcher); err != nil {
		t.Errorf("rejected the complete group after the target branch advanced: %v", err)
	}
}

func TestGroupPlanNeverUsesTheRegistry(t *testing.T) {
	dir := previewRepo(t)
	target := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "test/integration/a.go"), "head\n")
	writeFile(t, filepath.Join(dir, "internal/service/upgrade/a.go"), "head\n")
	first := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "website/b.md"), "head\n")
	second := commitFixture(t, dir)
	t.Chdir(dir)
	var lanes []previewLane
	for _, forks := range [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}} {
		group := mergeGroup{target, first, second, []groupMember{
			{21, first, first, &forks[0], []string{}}, {22, second, second, &forks[1], []string{"ci:backup"}},
		}}
		for _, matcher := range []string{shellMatcher, goMatcher} {
			plan, err := planGroup(t, target, group, matcher)
			if err != nil {
				t.Fatal(err)
			}
			checks := plan.Expected.Checks
			if checks["build-e2e-images"] || checks["e2e"] || checks["operator-upgrade-e2e"] ||
				!checks["build-e2e-image-artifacts"] || !checks["fork-e2e"] || !checks["fork-operator-upgrade-e2e"] {
				t.Errorf("%s: members from forks %v do not use artifacts: %v", matcher, forks, checks)
			}
			if plan.Fork != (forks[0] || forks[1]) || !reflect.DeepEqual(plan.Group.Members, group.Members) {
				t.Errorf("%s: the plan lost the origin of the members: %+v", matcher, plan)
			}
			if lanes == nil {
				lanes = plan.Lanes
			}
			if len(lanes) == 0 || !reflect.DeepEqual(plan.Lanes, lanes) {
				t.Errorf("%s: the origin of the members %v changes the scenarios", matcher, forks)
			}
		}
	}
}

// The shell matcher must still plan unknown paths if the Go matcher cannot read a rule.
func TestGroupMatchersAreIndependent(t *testing.T) {
	dir := previewRepo(t)
	copySelector(t, dir)
	writeFile(t, filepath.Join(dir, sealPaths), `^(x)\1$`+"\n") // Valid for grep, unsupported by Go.
	target := commitFixture(t, dir)
	writeFile(t, filepath.Join(dir, "new-component/main.rs"), "head\n")
	writeFile(t, filepath.Join(dir, "website/new.md"), "head\n")
	head := commitFixture(t, dir)
	t.Chdir(dir)
	fork := false
	group := mergeGroup{target, target, head, []groupMember{{21, head, head, &fork, []string{}}}}
	plan, err := planGroup(t, target, group, shellMatcher)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Expected.E2E.Full || !slices.Equal(plan.Unrouted, []string{"new-component/main.rs"}) {
		t.Errorf("incorrect shell plan: %+v", plan)
	}
	if _, err := planGroup(t, target, group, goMatcher); err == nil || !strings.Contains(err.Error(), "e2e_seal routing") {
		t.Errorf("the Go matcher did not report its own failure: %v", err)
	}
	writeFile(t, filepath.Join(dir, "hack/ci/route-paths.sh"), "exit 3\n")
	if _, err := selectorUnrouted(dir, []string{"website/new.md"}); err == nil {
		t.Error("a failed shell matcher looks like a routed path")
	}
}

func TestCIPlansAMergeGroup(t *testing.T) {
	matrix := advisoryMatrixPath(t) // Read the workflow before the fixture becomes the working directory.
	dir, group := queueFixture(t)
	t.Chdir(dir)
	gitCommand(t, dir, "checkout", "--quiet", "--detach", group.Head)
	preview, err := planGroup(t, group.Target, group, goMatcher)
	if err != nil {
		t.Fatal(err)
	}
	event := map[string]any{"merge_group": map[string]string{"base_sha": group.Base, "head_sha": group.Head}}
	artifacts := recordComparison(t, matrix, preview, event)
	file := func(name string) string { return filepath.Join(artifacts, name) }
	if err := writeJSON(file("ci-routing/group.json"), group); err != nil {
		t.Fatal(err)
	}
	plan := func(options ...string) error {
		return run(append([]string{"plan", "--event", file("event.json"), "--event-name", eventMergeGroup,
			"--repository", "owner/repo", "--sha", group.Head, "--routing", file("ci-routing/routing.json"),
			"--changed-paths", file("ci-routing/changed-paths"), "--plan", file("ci-routing/expected-checks.json"),
			"--group", file("ci-routing/group.json"), "--target", group.Target}, options...))
	}
	if err := plan(); err != nil {
		t.Fatal(err)
	}
	var recorded checkPlan
	var routing map[string]string
	if err := errors.Join(readJSON(file("ci-routing/expected-checks.json"), &recorded),
		readJSON(file("ci-routing/routing.json"), &routing)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recorded, preview.Expected) || !maps.Equal(routing, preview.Routing) {
		t.Errorf("CI plan differs from the preview: %+v", recorded)
	}
	if log, err := comparePlans(dir, artifacts, eventMergeGroup, group.Head); err != nil {
		t.Errorf("both matchers must reproduce the recorded plan: %v\n%s", err, log)
	}
	// CI Measurement uses a new checkout, which has only the history of the group.
	fresh := previewRepo(t)
	gitCommand(t, dir, "config", "uploadpack.allowAnySHA1InWant", "true")
	gitCommand(t, fresh, "remote", "add", "origin", dir)
	gitCommand(t, fresh, "fetch", "--quiet", "origin", group.Head)
	gitCommand(t, fresh, "checkout", "--quiet", "--force", "--detach", group.Head)
	absent := exec.Command("git", "-C", fresh, "cat-file", "-e", group.Members[2].Head)
	if absent.Run() == nil {
		t.Fatal("fixture must not contain the head of a squashed member")
	}
	if log, err := comparePlans(fresh, artifacts, eventMergeGroup, group.Head); err != nil {
		t.Errorf("a new checkout must reproduce the recorded plan: %v\n%s", err, log)
	}
	for name, options := range map[string][]string{
		"group without members":       {"--group", "", "--target", ""},
		"group without a target":      {"--target", ""},
		"predecessor as the target":   {"--target", group.Base},
		"members of a pull request":   {"--event-name", eventPullRequest},
		"commit outside the checkout": {"--sha", group.Base},
	} {
		if plan(options...) == nil {
			t.Errorf("accepted %s", name)
		}
	}
	// A record of another group must not replace the members of this event.
	event["merge_group"].(map[string]string)["base_sha"] = group.Target
	if err := writeJSON(file("event.json"), event); err != nil {
		t.Fatal(err)
	}
	if plan() == nil {
		t.Error("accepted a group with another event base")
	}
	if _, err := comparePlans(dir, artifacts, eventMergeGroup, group.Head); err == nil {
		t.Error("compared a group with another event base")
	}
}

// Run the planning step of the workflow with the record that the member check writes.
func TestWorkflowPlansAMergeGroup(t *testing.T) {
	steps := readChannelWorkflow(t, "../../../.github/workflows/ci.yml").Jobs[changesJob].Steps
	members := slices.IndexFunc(steps, func(step channelStep) bool { return step.ID == "group" })
	planner := slices.IndexFunc(steps, func(step channelStep) bool { return step.ID == "plan" })
	if members < 0 || planner < members || steps[members].If != "github.event_name == 'merge_group'" ||
		steps[members].Run != "python3 hack/ci/merge-group.py members --output artifacts/ci-routing/group.json" ||
		steps[planner].Env["GROUP_TARGET"] != "${{ steps.group.outputs.target }}" {
		t.Fatal("the workflow must verify the members before it plans a group")
	}
	dir, group := queueFixture(t)
	gitCommand(t, dir, "checkout", "--quiet", "--detach", group.Head)
	writeFile(t, filepath.Join(dir, ".git/info/exclude"), "artifacts/\n")
	routing, event := filepath.Join(dir, "artifacts/ci-routing"), filepath.Join(t.TempDir(), "event.json")
	writeFile(t, filepath.Join(routing, "group.json"), "")
	output := filepath.Join(t.TempDir(), "output")
	writeFile(t, output, "")
	if err := errors.Join(writeJSON(filepath.Join(routing, "group.json"), group), writeJSON(event, map[string]any{
		"merge_group": map[string]string{"base_sha": group.Base, "head_sha": group.Head},
	})); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", steps[planner].Run)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GITHUB_EVENT_NAME="+eventMergeGroup, "GITHUB_EVENT_PATH="+event,
		"GITHUB_OUTPUT="+output, "GITHUB_REF=refs/heads/gh-readonly-queue/"+trialBranch+"/pr-13-"+group.Base,
		"GITHUB_REPOSITORY=owner/repo",
		"GITHUB_SHA="+group.Head, "GITHUB_STEP_SUMMARY="+filepath.Join(t.TempDir(), "summary"), "GOFLAGS="+trimmedBuild,
		"GROUP_TARGET="+group.Target, "ROUTING_JSON={}")
	if log, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("plan the group: %v\n%s", err, log)
	}
	outputs := readOutputs(t, output)
	var checks map[string]bool
	if err := json.Unmarshal([]byte(outputs["expected_checks"]), &checks); err != nil {
		t.Fatal(err)
	}
	if !checks["docs"] || !checks["test-unit"] || !checks["fork-e2e"] || checks["build-e2e-images"] ||
		outputs["build_seal_fixtures"] != routingTrue || outputs["toolchain"] != routingFalse {
		t.Errorf("incorrect group outputs: %v", outputs)
	}
}

// trialBranch is the disposable queue target of this rehearsal.
const trialBranch = "ci/queue-trial-0ce3f1e"

// The release check of a group must stay as limited as the gate for pull requests.
func TestReleaseGroupWorkflowReadsOnly(t *testing.T) {
	data, err := os.ReadFile("../../../.github/workflows/release-group.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Name        string            `yaml:"name"`
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []channelStep     `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	trigger := map[string]any{eventMergeGroup: map[string]any{
		"types": []any{"checks_requested"}, "branches": []any{trialBranch}}}
	read := map[string]string{"actions": "read", "contents": "read", "pull-requests": "read"}
	gate := workflow.Jobs["gate"]
	if !reflect.DeepEqual(workflow.On, trigger) || !maps.Equal(workflow.Permissions, read) || len(workflow.Jobs) != 1 ||
		gate.Name != "Gate Release PR Merge" || gate.If != "" || gate.Permissions != nil {
		t.Error("the workflow must only read, and always report the required check for groups on the trial branch")
	}
	if strings.Contains(string(data), "secrets.") {
		t.Error("the release check of a group must not receive repository secrets")
	}
	for i, step := range gate.Steps {
		if strings.HasPrefix(step.Uses, "actions/checkout@") && (step.With["persist-credentials"] != routingFalse ||
			step.With["ref"] != "refs/heads/"+trialBranch) {
			t.Error("the release check must not check out the group or keep credentials")
		}
		if i > 1 && step.If != "steps.inspect.outputs.release != 'false'" {
			t.Errorf("%q can be skipped for a release", step.Name)
		}
		_, token := step.Env["GH_TOKEN"]
		reads := strings.Contains(step.Run, "merge-group.py inspect") || strings.Contains(step.Run, "merge-group.py decide")
		if token != reads {
			t.Errorf("%q has the wrong access to the token", step.Name)
		}
	}
}
