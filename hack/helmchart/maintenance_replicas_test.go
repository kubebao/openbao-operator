package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	syaml "sigs.k8s.io/yaml"
)

func TestHelmMaintenanceReplicas(t *testing.T) {
	for _, mode := range []string{"multi", "single"} {
		for _, replicas := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/%d", mode, replicas), func(t *testing.T) {
				rendered := renderChart(t, "--set", "tenancy.mode="+mode,
					"--set", "tenancy.targetNamespace=openbao",
					"--set", fmt.Sprintf("controller.replicas=%d", replicas),
					"--set", fmt.Sprintf("provisioner.replicas=%d", replicas))
				count := 0
				for _, document := range bytes.Split(rendered, []byte("\n---")) {
					var object struct {
						Kind string `json:"kind"`
						Spec struct {
							Replicas *int `json:"replicas"`
						} `json:"spec"`
					}
					if err := syaml.Unmarshal(document, &object); err != nil {
						t.Fatal(err)
					}
					if object.Kind != "Deployment" {
						continue
					}
					count++
					if object.Spec.Replicas == nil || *object.Spec.Replicas != replicas {
						t.Fatalf("Deployment must retain requested replicas=%d", replicas)
					}
				}
				want := 2
				if mode == "single" {
					want = 1
				}
				if count != want {
					t.Fatalf("rendered %d Deployments, want %d", count, want)
				}
			})
		}
	}
}

// Releases that the 0.7 API group migration moved keep controller.apiMigrationHold=false in their values.
// An active hold must fail instead of being ignored, because this version cannot hold operations.
func TestHelmAcceptsOnlyReleasedMigrationHold(t *testing.T) {
	renderChart(t, "--set", "controller.apiMigrationHold=false")
	output, err := exec.CommandContext(t.Context(), "helm", "template", "test",
		filepath.Join("..", "..", "charts", "openbao-operator"), "--set", "controller.apiMigrationHold=true").CombinedOutput()
	if err == nil || !strings.Contains(string(output), "apiMigrationHold") {
		t.Fatalf("an active hold must fail schema validation: error=%v\n%s", err, output)
	}
}

func TestHelmRejectsInvalidMaintenanceValues(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not available")
	}
	for _, value := range []string{
		"controller.replicas=-1",
		"provisioner.replicas=-1",
		"healthProbes.readinessPeriodSeconds=0",
	} {
		t.Run(value, func(t *testing.T) {
			chart := filepath.Join("..", "..", "charts", "openbao-operator")
			cmd := exec.CommandContext(t.Context(), "helm", "template", "test", chart,
				"--namespace", "openbao", "--set", value)
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "minimum") {
				t.Fatalf("%s must fail schema validation: error=%v\n%s", value, err, output)
			}
		})
	}
}
