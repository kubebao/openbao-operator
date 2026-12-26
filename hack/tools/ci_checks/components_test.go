package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var componentJobs = []string{
	"openbao-policy-26", "openbao-policy-27", "openbao-tls-27", "openbao-jwt-26", "openbao-jwt-27",
}

func checkComponentJobs(t *testing.T, plan checkPlan) {
	t.Helper()
	want := plan.Checks["test-unit"]
	results := successfulResults(plan)
	if err := validateResults(plan, plan.SHA, results); err != nil {
		t.Fatal(err)
	}
	for _, job := range componentJobs {
		if selected, ok := plan.Checks[job]; !ok || selected != want || selected != plan.Checks["test-integration"] {
			t.Fatalf("%s must follow both Go jobs", job)
		}
		if !want {
			continue
		}
		for _, result := range []string{"failure", "skipped", "cancelled", "timed_out", ""} {
			results[job] = jobResult{result}
			if result == "" {
				delete(results, job)
			}
			if err := validateResults(plan, plan.SHA, results); err == nil {
				t.Errorf("accepted %s result %q", job, result)
			}
		}
		results[job] = jobResult{"success"}
	}
}

func TestIndependentComponentJobs(t *testing.T) {
	data, err := os.ReadFile("../../../" + ciWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Needs yaml.Node
			Steps []struct {
				Uses, Run, If string
				With          map[string]string
				Ignore        bool `yaml:"continue-on-error"`
			}
			Ignore      bool `yaml:"continue-on-error"`
			Permissions yaml.Node
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"ci-required", "build-edge-candidate"} {
		var needs []string
		node := workflow.Jobs[gate].Needs
		if err := node.Decode(&needs); err != nil {
			t.Fatal(err)
		}
		for _, name := range componentJobs {
			if !slices.Contains(needs, name) {
				t.Errorf("%s does not wait for %s", gate, name)
			}
		}
	}
	for _, name := range componentJobs {
		job := workflow.Jobs[name]
		if job.Needs.Value != "changes" || job.Ignore || job.Permissions.Kind != 0 || len(job.Steps) != 5 {
			t.Fatalf("%s must run independently with inherited read permissions", name)
		}
		run, upload := job.Steps[3], job.Steps[4]
		if run.If != "" || run.Ignore || !strings.Contains(run.Run, "set -euo pipefail") ||
			!strings.Contains(run.Run, `go run ./hack/tools/openbao_component | tee "$RUNNER_TEMP/component.txt"`) ||
			upload.If != "always()" || !strings.HasPrefix(upload.Uses, "actions/upload-artifact@") ||
			upload.With["path"] != "${{ runner.temp }}/component.txt" || upload.With["overwrite"] != "" ||
			upload.With["name"] != "component-${{ github.job }}-${{ github.run_id }}-${{ github.run_attempt }}" {
			t.Errorf("%s must preserve test status and isolate attempt evidence", name)
		}
	}
	for _, name := range []string{"test-unit", "test-integration"} {
		for _, step := range workflow.Jobs[name].Steps {
			if strings.Contains(step.Uses, "docker") || strings.Contains(step.Run, "openbao") {
				t.Errorf("%s still requires Docker", name)
			}
		}
	}
}
