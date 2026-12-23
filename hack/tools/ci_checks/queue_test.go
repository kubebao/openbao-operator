package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIsolatedQueuePlan(t *testing.T) {
	t.Parallel()
	const base = "refs/heads/ci/queue-rehearsal-6186cc8"
	const ref = "refs/heads/gh-readonly-queue/ci/queue-rehearsal-6186cc8/pr-7-a"
	const repo = "kubebao/openbao-operator"
	sha := strings.Repeat("a", 40)
	event := func(baseRef, baseSHA, headRef, headSHA string) eventPayload {
		t.Helper()
		var e eventPayload
		data, err := json.Marshal(map[string]any{"action": "checks_requested", "merge_group": map[string]string{
			"base_ref": baseRef, "base_sha": baseSHA, "head_ref": headRef, "head_sha": headSHA,
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	before := strings.Repeat("b", 40)
	routes := emptyRouting()
	for _, key := range []string{"docs", "workflow", "go_tests", "e2e", "e2e_hardened"} {
		routes[key] = routingTrue
	}
	build := func(e eventPayload) (checkPlan, error) {
		return buildPlan("merge_group", ref, repo, sha, e, routes)
	}
	plan, err := build(event(base, before, ref, sha))
	if err != nil {
		t.Fatal(err)
	}
	if plan.SHA != sha || plan.Event != "merge_group" || !plan.E2E.Scopes["hardened"] {
		t.Fatalf("unexpected queue plan: %+v", plan)
	}
	for _, name := range []string{
		"docs", "workflow-lint", "test-unit", "test-integration",
		"build-e2e-image-artifacts", "fork-e2e", "fork-operator-upgrade-e2e",
	} {
		if !plan.Checks[name] {
			t.Errorf("missing %s", name)
		}
	}
	for _, name := range []string{"build-e2e-images", "operator-upgrade-e2e", "e2e"} {
		if plan.Checks[name] {
			t.Errorf("registry path selected: %s", name)
		}
	}
	for reason, input := range map[string]eventPayload{
		"missing group": {},
		"another base":  event("refs/heads/main", before, ref, sha),
		"no base":       event(base, "", ref, sha),
		"stale head":    event(base, before, ref, before),
		"another group": event(base, before, ref+"2", sha),
		"empty group":   event(base, sha, ref, sha),
	} {
		if _, err := build(input); err == nil {
			t.Errorf("accepted %s", reason)
		}
	}
}
