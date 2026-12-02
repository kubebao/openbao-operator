package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseArtifactPartialRetries(t *testing.T) {
	for _, name := range []string{"release-candidate.yml", "release.yml", "reusable-channel-hardening.yml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Jobs map[string]struct {
					Steps []struct {
						Uses string `yaml:"uses"`
						With struct {
							Name      string `yaml:"name"`
							Overwrite bool   `yaml:"overwrite"`
						} `yaml:"with"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			// Simulate retained artifacts from attempt 1. A producer rerun must
			// replace a stable name or upload under a new attempt-specific name.
			for job, definition := range workflow.Jobs {
				for _, step := range definition.Steps {
					if strings.HasPrefix(step.Uses, "actions/upload-artifact@") &&
						!strings.Contains(step.With.Name, "github.run_attempt") && !step.With.Overwrite {
						t.Errorf("%s artifact %q conflicts with the retained upload on a producer retry", job, step.With.Name)
					}
				}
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
