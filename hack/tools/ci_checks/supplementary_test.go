package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSupplementaryIdentity(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			PullRequest struct {
				Types []string `yaml:"types"`
			} `yaml:"pull_request"`
		} `yaml:"on"`
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	// A skipped job with the required name could also satisfy branch protection.
	// Use a single gate whose name depends only on the event.
	const gate = "${{ github.event_name == 'workflow_dispatch' && 'CI Supplementary' || " +
		"github.event.pull_request.draft && 'CI Draft' || 'CI Required' }}"
	if !slices.Contains(workflow.On.PullRequest.Types, "ready_for_review") {
		t.Error("a draft that becomes ready must start the full plan")
	}
	const group = "${{ github.workflow }}-${{ github.event_name }}-" +
		"${{ github.event_name == 'workflow_dispatch' && github.run_id || github.event.pull_request.number || github.ref }}"
	if workflow.Jobs["ci-required"].Name != gate {
		t.Errorf("unexpected gate name %q", workflow.Jobs["ci-required"].Name)
	}
	const cancel = "${{ github.event_name != 'workflow_dispatch' }}"
	if workflow.Concurrency.Group != group || workflow.Concurrency.Cancel != cancel {
		t.Errorf("dispatch must be isolated by run, PR by number and main by ref: %+v", workflow.Concurrency)
	}
}

func TestAutomaticCoverageWithoutLabels(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path, scope, label string
	}{
		{"internal/platform/constants/upgrade.go", "upgrade", "upgrades"},
		{"hack/ci/Dockerfile.fast.backup", "backup", "backup"},
		{"internal/app/openbaocluster/patch.go", "hardened", "controller"},
		{"internal/platform/predicates/cluster.go", "hardened", "controller"},
		{"internal/platform/statuspatch/status.go", "hardened", "controller"},
		{"internal/service/certs/client.go", "hardened", "security"},
		{".trivyignore", "hardened", "security"},
		{"config/policy/example.yaml", "hardened", "admission"},
		{"cmd/provisioner/main.go", "hardened", "provisioner"},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			routes, err := runRouting(t, "", test.path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "ref", "owner/repo", "sha", prEvent(head), routes)
				if err != nil {
					t.Fatal(err)
				}
				if !plan.E2E.Scopes[test.scope] || plan.E2E.IncludePentest != (test.scope == "hardened") {
					t.Errorf("unlabelled %s lost %s coverage: %+v", head, test.label, plan.E2E)
				}
				labelled, err := buildPlan(eventPullRequest, "ref", "owner/repo", "sha", prEvent(head, test.label), routes)
				if err != nil || !reflect.DeepEqual(plan, labelled) {
					t.Errorf("triage label changed the plan for %s: %v", head, err)
				}
			}
		})
	}
}

func TestRequestsAddToPathMinimum(t *testing.T) {
	const repo = "owner/repo"
	routes := emptyRouting()
	routes["go_tests"], routes["e2e"], routes["e2e_backup"] = routingTrue, routingTrue, routingTrue
	for _, head := range []string{repo, "fork/repo"} {
		plan := func(sha string, labels ...string) checkPlan {
			t.Helper()
			got, err := buildPlan(eventPullRequest, "refs/pull/42/merge", repo, sha, prEvent(head, labels...), routes)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		base := plan("a")
		triage := plan("a", "backup", "upgrades", "security", "provisioner", "admission", "controller")
		if !reflect.DeepEqual(base, triage) {
			t.Error("triage label timing changed required checks")
		}
		both := plan("a", "ci:upgrade", "ci:seal")
		next := plan("b", "ci:seal")
		if !both.E2E.Scopes["upgrade"] || next.E2E.Scopes["upgrade"] || !reflect.DeepEqual(base, plan("a")) {
			t.Error("removing a request must affect only subsequent plans")
		}
		for _, p := range []checkPlan{both, next} {
			if !p.E2E.Scopes["seal"] || !p.E2E.Scopes["backup"] || !p.E2E.Scopes["always"] ||
				!reflect.DeepEqual(p.Checks, base.Checks) {
				t.Errorf("request displaced path checks on %s: %+v", head, p)
			}
		}
	}
}

func TestSupplementarySuccessCannotReplaceRequiredGraph(t *testing.T) {
	const repo = "owner/repo"
	dir := t.TempDir()
	path, needs := filepath.Join(dir, "plan"), filepath.Join(dir, "needs")
	check := func(event, sha string, plan checkPlan, results map[string]jobResult) error {
		t.Helper()
		if err := writeJSON(path, plan); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(needs, results); err != nil {
			t.Fatal(err)
		}
		return run([]string{"check", "--event-name", event, "--sha", sha, "--plan", path, "--needs", needs})
	}
	planFor := func(event, sha string, keys ...string) (checkPlan, map[string]jobResult) {
		t.Helper()
		routes := emptyRouting()
		for _, key := range keys {
			routes[key] = routingTrue
		}
		p, err := buildPlan(event, "refs/heads/main", repo, sha, prEvent(repo), routes)
		if err != nil {
			t.Fatal(err)
		}
		return p, successfulResults(p)
	}
	for _, event := range []string{eventPullRequest, eventPush} {
		required, results := planFor(event, "a", "go_tests")
		if err := check(event, "a", required, results); err != nil {
			t.Fatal(err)
		}
		for _, sha := range []string{"a", "b"} {
			extra, success := planFor(eventWorkflowDispatch, sha, "manual_e2e_requested", "manual_backup_e2e")
			if err := check(eventWorkflowDispatch, sha, extra, success); err != nil {
				t.Fatal(err)
			}
			if check(event, "a", extra, success) == nil || check(event, "a", required, success) == nil {
				t.Fatalf("supplementary success on %s satisfied %s", sha, event)
			}
			results["test-unit"] = jobResult{"failure"}
			if check(event, "a", required, results) == nil {
				t.Fatal("failed unit tests accepted")
			}
			delete(results, "test-unit")
			if check(event, "a", required, results) == nil {
				t.Fatal("missing unit tests accepted")
			}
		}
	}
}

func TestLabelRequestsUseExactHead(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci-label-dispatch.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On          map[string]struct{ Types []string } `yaml:"on"`
		Concurrency yaml.Node
		Jobs        map[string]struct {
			If    string
			Steps []maintenanceStep
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["dispatch"]
	const guard = "github.event.pull_request.base.ref == 'main' && " +
		"github.event.pull_request.head.repo.full_name == github.repository && github.actor != 'dependabot[bot]' && " +
		`contains(fromJSON('["ci:full-e2e","ci:backup","ci:upgrade","ci:hardened","ci:seal"]'), github.event.label.name)`
	if len(workflow.On) != 1 || !slices.Equal(workflow.On["pull_request_target"].Types, []string{"labeled"}) ||
		!workflow.Concurrency.IsZero() || job.If != guard || len(job.Steps) != 1 {
		t.Fatal("only independent same-repository request additions may dispatch CI")
	}
	dir := t.TempDir()
	// Capture each POST locally. An old workflow can reject the new input.
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
echo called >> calls
cat > payload
exit "$RESPONSE"
`)
	if err := os.Chmod(filepath.Join(dir, "gh"), 0700); err != nil {
		t.Fatal(err)
	}
	request := func(label string, response int) error {
		t.Helper()
		writeFile(t, filepath.Join(dir, "event"), fmt.Sprintf(`{"label":{"name":%q},
			"pull_request":{"number":42,"head":{"ref":"topic","sha":"a"},
			"labels":[{"name":"ci:backup"},{"name":"ci:upgrade"},{"name":"security"}]}}`, label))
		cmd := exec.Command("bash", "-c", job.Steps[0].Run)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "REPO=owner/repo", "GITHUB_EVENT_PATH=event",
			"RESPONSE=" + strconv.Itoa(response)}
		return cmd.Run()
	}
	for _, scope := range []string{"full", "backup", "upgrade", "hardened", "seal"} {
		label := "ci:" + scope
		if scope == "full" {
			label = "ci:full-e2e"
		}
		if err := request(label, 0); err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Ref    string
			Inputs map[string]any
		}
		if err := readJSON(filepath.Join(dir, "payload"), &payload); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"pr_number": "42", "expected_head_sha": "a"}
		for _, name := range []string{"full", "backup", "upgrade", "hardened", "seal"} {
			want["force_"+name+"_e2e"] = scope == name
		}
		if payload.Ref != "topic" || !reflect.DeepEqual(payload.Inputs, want) {
			t.Fatalf("unexpected %s payload: %+v", label, payload)
		}
	}
	if request("ci:seal", 1) == nil {
		t.Fatal("rejected dispatch succeeded")
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || strings.Count(string(calls), "called") != 6 {
		t.Fatalf("expected one attempt per request, including the rejected dispatch: %q, %v", calls, err)
	}
}

func TestRoutesWithoutADiff(t *testing.T) {
	var script string
	for _, step := range readWorkflow(t)[changesJob].Steps {
		if step.ID == "diff" {
			script = step.Run
		}
	}
	for _, test := range []struct {
		name, event, expected string
		rejected              bool
	}{
		{"manual", eventWorkflowDispatch, "", false},
		{"same revision", eventWorkflowDispatch, "a", false},
		{"branch advanced", eventWorkflowDispatch, "b", true},
		{"merge group", eventMergeGroup, "", false},
		{"push", eventPush, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "outputs")
			manual := strconv.FormatBool(test.event == eventWorkflowDispatch)
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"), "EVENT_NAME=" + test.event, "GITHUB_SHA=a", "EXPECTED_HEAD_SHA=" + test.expected,
				"GITHUB_OUTPUT=" + output, "MANUAL_E2E_REQUESTED=" + manual, "MANUAL_FULL_E2E=false",
				"MANUAL_BACKUP_E2E=" + manual, "MANUAL_UPGRADE_E2E=false", "MANUAL_HARDENED_E2E=false",
				"MANUAL_SEAL_E2E=" + manual,
			}
			log, err := cmd.CombinedOutput()
			if test.rejected {
				if err == nil || !strings.Contains(string(log), "no longer matches") {
					t.Fatalf("stale dispatch must fail before planning: %v, %s", err, log)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s: %v, %s", test.event, err, log)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for line := range strings.Lines(string(data)) {
				key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
				got[key] = value
			}
			want := emptyRouting()
			for _, key := range []string{"manual_e2e_requested", "manual_backup_e2e", "manual_seal_e2e"} {
				want[key] = manual
			}
			if test.event != eventWorkflowDispatch {
				for key := range routeRules {
					want[key] = routingTrue
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected routes: %v", got)
			}
		})
	}
}
