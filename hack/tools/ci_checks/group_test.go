package main

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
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
	// Only a local preview accepts a group. CI still rejects the event.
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
			forkOnly := strings.HasPrefix(job, "fork-") || job == "build-e2e-image-artifacts"
			if required == forkOnly {
				t.Errorf("%s: %s required = %t", matcher, job, required)
			}
		}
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
