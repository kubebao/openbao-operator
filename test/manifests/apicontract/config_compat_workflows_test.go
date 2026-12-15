package apicontract

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConfigCompatibilityChangeRouting(t *testing.T) {
	paths := []string{
		"hack/ci/openbao-config-compat.sh", "hack/ci/openbao-config-compat/manifest.json",
		"hack/ci/openbao-config-compat/testdata/unknown_raft.hcl",
		"hack/tools/openbao/config_compat/contract.go", "hack/tools/openbao/config_compat/harness.go.tmpl",
		"hack/tools/openbao/config_schema/main.go", "hack/tools/openbao/operator_schema_drift/main.go",
		"hack/tools/openbao/internal/configschema/schema.go", "internal/adapter/config/render_storage.go",
		"internal/port/openbao/tls.go", "api/v1alpha1/openbaocluster_configuration_types.go",
		".github/actions/run-openbao-config-compat/action.yml", ".github/actions/setup-repo-tools/action.yml",
		".github/workflows/ci.yml", ".github/workflows/nightly.yml", "mk/development.mk",
		"vendor/modules.txt", "test/manifests/apicontract/config_compat_workflows_test.go",
		"website/content/contribute/testing.md",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			outputs := routingForPath(t, path)
			if got, want := outputs["config_compat"], strconv.FormatBool(!strings.HasPrefix(path, "website/")); got != want {
				t.Fatalf("config_compat = %q, want %s", got, want)
			}
		})
	}
}

func TestChangeRoutingFailsClosedWhenGitCannotResolveDiff(t *testing.T) {
	script := findStep(t, readWorkflow(t, "ci.yml").Jobs["changes"], "Detect chart changes").Run
	for _, failure := range []string{"cat-file", "fetch", "diff"} {
		t.Run(failure, func(t *testing.T) {
			outputPath := filepath.Join(t.TempDir(), "outputs")
			env := append(routingEnv(t, outputPath), "FAIL_GIT="+failure)
			output, err := runCommand(t, repositoryRoot(t), env, "bash", "-ec", script)
			if err == nil {
				t.Fatalf("failed git %s must stop routing, got %s", failure, output)
			}
			data, readErr := os.ReadFile(outputPath)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if strings.Contains(string(data), "config_compat=false") {
				t.Fatal("diff failure was reported as no changes")
			}
		})
	}
}

func TestConfigCompatibilityVersionMatrixComesFromManifest(t *testing.T) {
	for _, name := range []string{"ci.yml", "nightly.yml"} {
		w := readWorkflow(t, name)
		found := false
		for _, step := range w.Jobs["openbao-config-compat"].Steps {
			if step.Uses != "./.github/actions/run-openbao-config-compat" {
				continue
			}
			found = true
			if step.With["versions"] != "" {
				t.Fatalf("%s duplicates the manifest version matrix", name)
			}
			if step.With["operator-schema-drift-image-tag"] != "" {
				t.Fatalf("%s limits schema coverage to one release", name)
			}
		}
		if !found {
			t.Fatalf("%s does not run config compatibility", name)
		}
	}
}
