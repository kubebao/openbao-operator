package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseCandidateOperatorUpgradeMatrix(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "release-candidate.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs struct {
			Upgrade struct {
				Strategy struct {
					Matrix struct {
						Include []struct {
							Kubernetes string
							Kubectl    string
						}
					}
				}
				Steps []codeQLStep
			} `yaml:"operator-upgrade-e2e"`
			Qualified struct {
				Needs []string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs.Upgrade
	rows := job.Strategy.Matrix.Include
	if len(rows) != 2 {
		t.Fatalf("want primary and chart minimum upgrade checks, got %v", rows)
	}
	clients := make(map[string]string)
	for _, row := range rows {
		clients[row.Kubernetes] = row.Kubectl
	}
	if client, ok := clients[""]; !ok || client != "" || clients["1.34.11"] != "v1.35.12" {
		t.Fatalf("unexpected operator upgrade versions: %v", clients)
	}
	var kubectl, kubernetes string
	for _, step := range job.Steps {
		if step.Uses == "./.github/actions/setup-kubernetes-tools" {
			kubectl = step.With["kubectl-version"]
		}
		if step.Run == "make test-e2e-operator-upgrade" {
			kubernetes = step.Env["OPERATOR_UPGRADE_E2E_KUBERNETES_VERSION"]
		}
	}
	if kubectl != "${{ matrix.kubectl }}" || kubernetes != "${{ matrix.kubernetes }}" {
		t.Errorf("operator upgrade does not use both overrides: kubectl=%q Kubernetes=%q", kubectl, kubernetes)
	}
	if !slices.Contains(workflow.Jobs.Qualified.Needs, "operator-upgrade-e2e") {
		t.Fatal("candidate qualification must require both operator upgrades")
	}
}
