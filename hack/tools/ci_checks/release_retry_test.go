package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func checkEvidenceUpload(t *testing.T, step codeQLStep, name, condition string) {
	t.Helper()
	if step.Name != name || step.If != condition ||
		step.With["overwrite"] != "" || step.With["if-no-files-found"] != "error" {
		t.Errorf("expected a required, write-once %q upload with condition %q", name, condition)
	}
}

func checksRetainedCandidate(step codeQLStep, permissions map[string]string) bool {
	const readPermission = "read"
	return step.Run == "bash hack/ci/check-release-artifact.sh release-candidate" &&
		step.If == "" && permissions["actions"] == readPermission &&
		step.Env["GH_TOKEN"] == "${{ secrets.GITHUB_TOKEN }}"
}

func TestReleaseArtifactPartialRetries(t *testing.T) {
	const overwriteEnabled = "true"
	for _, name := range []string{"release-candidate.yml", "release.yml", "reusable-channel-hardening.yml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Jobs map[string]struct {
					Name        string            `yaml:"name"`
					Permissions map[string]string `yaml:"permissions"`
					Steps       []codeQLStep      `yaml:"steps"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			candidates, reports, diagnostics := 0, 0, 0
			for job, definition := range workflow.Jobs {
				guarded, staged := false, false
				for _, step := range definition.Steps {
					if step.ID == "retained" {
						guarded = checksRetainedCandidate(step, definition.Permissions)
					}
					if job == "package" && strings.Contains(step.Run, "check-release-artifact.sh") {
						t.Error("restaging verified assets must not require a previous report")
					}
					if !strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
						continue
					}
					artifact := step.With["name"]
					switch {
					case artifact == "release-candidate":
						candidates++
						if !guarded || definition.Name != "Verify Byte Reproducibility" {
							t.Errorf("%s must only upload %q after checking retained evidence", job, artifact)
						}
						checkEvidenceUpload(t, step, "Upload qualified candidate payloads", "steps.retained.outputs.upload == 'true'")
					case artifact == "release-byte-verified-assets":
						staged = definition.Name == "Package Release Payloads" &&
							step.With["overwrite"] == overwriteEnabled && step.If == ""
					case artifact == "release-reproducibility-report-${{ github.run_attempt }}":
						reports++
						if !staged {
							t.Error("upload a new report only after the verified assets are staged")
						}
						checkEvidenceUpload(t, step, "Upload attempt reproducibility report", "")
					case artifact == "release-reproducibility-report-failed-${{ github.run_attempt }}":
						if step.If == "failure() || cancelled()" && step.With["overwrite"] == "" {
							diagnostics++
						}
					case artifact == "release-reproducibility-report":
						t.Error("a retry can replace a report selected by an earlier release")
					case !strings.Contains(artifact, "github.run_attempt") && step.With["overwrite"] != overwriteEnabled:
						t.Errorf("%s artifact %q conflicts with the retained upload on a producer retry", job, artifact)
					}
				}
			}
			if name == "release-candidate.yml" && candidates != 1 {
				t.Errorf("expected one candidate upload, got %d", candidates)
			}
			if name == "release.yml" && (reports != 1 || diagnostics != 1) {
				t.Error("record successful and failed comparisons separately for each attempt")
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
