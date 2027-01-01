package apicontract

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// Execute the workflow's actual gate in an isolated checkout fixture. Refreshing
// the inventory must not authorize removal or tighter validation of released fields.
func TestWorkflowAPIContractCommands(t *testing.T) {
	tests := []struct {
		name     string
		mutation func(*apiextensionsv1.JSONSchemaProps)
		refresh  bool
		want     string
	}{
		{name: "released schema passes"},
		{
			name: "reviewed optional addition passes",
			mutation: func(spec *apiextensionsv1.JSONSchemaProps) {
				ingress := spec.Properties["ingress"]
				ingress.Properties["futureOption"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
			},
			refresh: true,
		},
		{
			name: "removed field fails even with refreshed inventory",
			mutation: func(spec *apiextensionsv1.JSONSchemaProps) {
				delete(spec.Properties["ingress"].Properties, "className")
			},
			refresh: true,
			want:    "field-removed",
		},
		{
			name: "tightened validation fails even with refreshed inventory",
			mutation: func(spec *apiextensionsv1.JSONSchemaProps) {
				ingress := spec.Properties["ingress"]
				field := ingress.Properties["host"]
				minimum := int64(2)
				field.MinLength = &minimum
				ingress.Properties["host"] = field
			},
			refresh: true,
			want:    "validation-tightened",
		},
		{
			name: "unclassified field fails",
			mutation: func(spec *apiextensionsv1.JSONSchemaProps) {
				spec.Properties["unclassified"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
			},
			want: "spec.unclassified: top-level field requires an explicit rule",
		},
		{
			name: "unreviewed nested addition fails",
			mutation: func(spec *apiextensionsv1.JSONSchemaProps) {
				spec.Properties["ingress"].Properties["futureOption"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
			},
			want: "is out of date",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyContractFixture(t)
			if tt.mutation != nil {
				mutateSchema(t, dir, "kubebao.org_openbaoclusters.yaml", tt.mutation)
			}
			if tt.refresh {
				output, err := runCommand(t, dir, nil, "make", "update-api-stability-inventory")
				if err != nil {
					t.Fatalf("refresh fixture inventory: %v\n%s", err, output)
				}
			}
			for workflow, job := range map[string]string{"ci.yml": ciContractJob, "release-candidate.yml": "api-contract"} {
				gate := readWorkflow(t, workflow).Jobs[job]
				step := findStep(t, gate, "Verify API contract")
				output, err := runCommand(t, dir, []string{"CRD_COMPAT_MODE=report"}, "bash", "-ec", step.Run)
				if tt.want == "" {
					if err != nil {
						t.Fatalf("%s gate rejected compatible fixture: %v\n%s", workflow, err, output)
					}
					continue
				}
				if err == nil || !strings.Contains(output, tt.want) {
					t.Fatalf("%s gate: error=%v, want rejection containing %q\n%s", workflow, err, tt.want, output)
				}
			}
			if tt.refresh && tt.want != "" {
				output, err := runCommand(t, dir, nil, "go", "run", "./hack/tools/crd_compatibility")
				if err == nil || !strings.Contains(output, tt.want) {
					t.Fatalf("checker default must enforce compatibility: error=%v\n%s", err, output)
				}
			}
		})
	}
}

// The startup probe limit first appeared after the migration baseline.
func TestStartupProbeLimitTightening(t *testing.T) {
	dir := copyContractFixture(t)
	tighten := func(parent apiextensionsv1.JSONSchemaProps) {
		startup := parent.Properties["probes"].Properties["startup"]
		field := startup.Properties["failureThreshold"]
		if field.Maximum == nil || *field.Maximum != 720 {
			t.Fatal("expected a startup probe failure threshold maximum of 720")
		}
		limit := 600.0
		field.Maximum = &limit
		startup.Properties["failureThreshold"] = field
	}
	mutateSchema(t, dir, "kubebao.org_openbaoclusters.yaml", func(spec *apiextensionsv1.JSONSchemaProps) {
		tighten(*spec)
		tighten(spec.Properties["backup"].Properties["restoreTest"].Properties["clusterTemplate"])
	})
	mutateSchema(t, dir, "kubebao.org_openbaorestores.yaml", func(spec *apiextensionsv1.JSONSchemaProps) {
		tighten(spec.Properties["clusterTemplate"])
	})
	if output, err := runCommand(t, dir, nil, "make", "update-api-stability-inventory"); err != nil {
		t.Fatalf("refresh fixture inventory: %v\n%s", err, output)
	}
	output, err := runCommand(t, dir, nil, "make", "verify-api-contract")
	if err == nil {
		t.Fatalf("gate accepted tighter probe limits:\n%s", output)
	}
	for _, want := range []struct{ kind, path string }{
		{"OpenBaoCluster", "spec.probes.startup.failureThreshold"},
		{"OpenBaoCluster", "spec.backup.restoreTest.clusterTemplate.probes.startup.failureThreshold"},
		{"OpenBaoRestore", "spec.clusterTemplate.probes.startup.failureThreshold"},
	} {
		row := "| review | validation-tightened | " + want.kind + "/v1alpha1 | `" + want.path +
			"` | maximum changed from \"720\" to \"600\" |"
		if !strings.Contains(output, row) {
			t.Errorf("missing tightened limit for %s:\n%s", want.path, output)
		}
	}
	output, err = runCommand(t, dir, nil, "make", "report-crd-compatibility", "CRD_COMPAT_TARGET=fixture")
	if err != nil {
		t.Fatalf("diagnostic report rejected tighter probe limits: %v\n%s", err, output)
	}
	for _, want := range []string{
		"CRD compatibility: 0.7.1 -> fixture (report-only)",
		"CRD compatibility: 0.6.1 -> fixture (report-only)",
		"3 declared group move(s)",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in diagnostic report:\n%s", want, output)
		}
	}
}

// The API-group move passes only under the reviewed declaration in the API
// contract. Without it, or with a declaration the CRDs do not satisfy, the
// checker rejects the released source CRDs as removed.
func TestAPIGroupMoveRequiresDeclaredTransition(t *testing.T) {
	declaration := "  - from: openbao.org\n    to: kubebao.org\n"
	tests := []struct {
		name        string
		replacement string
		want        string
	}{
		{name: "no declaration", replacement: "", want: "| breaking | field-removed |"},
		{
			name:        "declaration names another destination group",
			replacement: "  - from: openbao.org\n    to: example.org\n",
			want:        "current CRDs have no openbaoclusters.example.org",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := copyContractFixture(t)
			path := filepath.Join(dir, "api/stability/v1alpha1.yaml")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			contract := string(data)
			if !strings.Contains(contract, declaration) {
				t.Fatalf("API contract does not declare the openbao.org move:\n%s", contract)
			}
			if tt.replacement == "" {
				start := strings.Index(contract, "groupTransitions:")
				end := strings.Index(contract, "acceptedChanges:")
				contract = contract[:start] + contract[end:]
			} else {
				contract = strings.Replace(contract, declaration, tt.replacement, 1)
			}
			if err := os.WriteFile(path, []byte(contract), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := runCommand(t, dir, nil, "make", "verify-crd-compatibility")
			if err == nil || !strings.Contains(output, tt.want) {
				t.Fatalf("error=%v, want rejection containing %q\n%s", err, tt.want, output)
			}
		})
	}
}

func copyContractFixture(t *testing.T) string {
	t.Helper()
	root := repositoryRoot(t)
	dir := t.TempDir()
	for _, path := range []string{"mk", "api/stability", "config/crd/bases"} {
		if err := os.CopyFS(filepath.Join(dir, path), os.DirFS(filepath.Join(root, path))); err != nil {
			t.Fatalf("copy fixture %s: %v", path, err)
		}
	}
	for _, path := range []string{"Makefile", "go.mod", "go.sum", "vendor", "hack"} {
		if err := os.Symlink(filepath.Join(root, path), filepath.Join(dir, path)); err != nil {
			t.Fatalf("link fixture %s: %v", path, err)
		}
	}
	return dir
}

func mutateSchema(t *testing.T, dir, file string, mutate func(*apiextensionsv1.JSONSchemaProps)) {
	t.Helper()
	path := filepath.Join(dir, "config/crd/bases", file)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(data, &crd); err != nil {
		t.Fatal(err)
	}
	root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	spec := root.Properties["spec"]
	mutate(&spec)
	root.Properties["spec"] = spec
	data, err = yaml.Marshal(crd)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func runCommand(t *testing.T, dir string, env []string, command string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	// Each schema has its own checkout. Omit temporary paths from the Go
	// tools that Make and the workflow build so they can share compiled code.
	cmd.Env = append(os.Environ(), "GOFLAGS_VENDOR=-mod=vendor -trimpath",
		"GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -trimpath"))
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}
