package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseArtifactPartialRetries(t *testing.T) {
	const readPermission = "read"
	for _, name := range []string{"release-candidate.yml", "release.yml", "reusable-channel-hardening.yml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Jobs map[string]releaseApprovalJob `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			// Cross-workflow readers retain a run ID and a fixed artifact name.
			// A later attempt must never replace what those readers will see.
			protected := map[string]string{
				"release-candidate.yml": "release-candidate",
				"release.yml":           "release-reproducibility-report",
			}[name]
			uploads := 0
			diagnostics := false
			for job, definition := range workflow.Jobs {
				guarded := false
				for _, step := range definition.Steps {
					if step.ID == "retained" {
						guarded = step.Run == "bash hack/ci/check-release-artifact.sh "+protected &&
							step.If == "" && definition.Permissions["actions"] == readPermission &&
							step.Env["GH_TOKEN"] == "${{ secrets.GITHUB_TOKEN }}"
					}
					if !strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
						continue
					}
					artifact := step.With["name"]
					switch {
					case protected != "" && artifact == protected:
						uploads++
						if !guarded || step.If != "steps.retained.outputs.upload == 'true'" ||
							step.With["overwrite"] != "" || step.With["if-no-files-found"] != "error" {
							t.Errorf("%s must only upload %q after checking retained evidence", job, artifact)
						}
					case artifact == "release-reproducibility-report-failed-${{ github.run_attempt }}":
						diagnostics = step.If == "failure() || cancelled()" && step.With["overwrite"] == ""
					case !strings.Contains(artifact, "github.run_attempt") && step.With["overwrite"] != "true":
						t.Errorf("%s artifact %q conflicts with the retained upload on a producer retry", job, artifact)
					}
				}
			}
			if protected != "" && uploads != 1 {
				t.Errorf("expected one producer for %q, got %d", protected, uploads)
			}
			if name == "release.yml" && !diagnostics {
				t.Error("record failed comparisons separately for each attempt")
			}
		})
	}
}

func TestReleaseGateEventsDoNotCancelRunningEvaluation(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "release-pr-gate.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if workflow.Concurrency.Cancel || !strings.Contains(workflow.Concurrency.Group, "github.event.pull_request.number") {
		t.Fatal("label and review events must queue a fresh evaluation for the PR without cancelling the running gate")
	}
}
