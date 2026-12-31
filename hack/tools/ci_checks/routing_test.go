package main

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func gitCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func readFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(data)
	}
	return files
}

func commitFixture(t *testing.T, dir string) string {
	t.Helper()
	gitCommand(t, dir, "add", ".")
	return commitIndex(t, dir)
}

// commitIndex does not use the Git configuration of the user, which CI does not have.
func commitIndex(t *testing.T, dir string) string {
	t.Helper()
	gitCommand(t, dir, "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
		"-c", "user.name=CI test", "-c", "user.email=ci@example.invalid", "commit", "--quiet", "-m", "fixture")
	return gitCommand(t, dir, "rev-parse", "HEAD")
}

func gitPaths(t *testing.T, dir string, args ...string) []string {
	t.Helper()
	return strings.FieldsFunc(gitCommand(t, dir, args...), func(r rune) bool { return r == 0 })
}

func readOutputs(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	outputs := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			outputs[key] = value
		}
	}
	return outputs
}

// checkGoRoutes compares the Go matcher with the outputs of the workflow for the same diff.
func checkGoRoutes(t *testing.T, paths []string, outputs map[string]string) {
	t.Helper()
	routes, _, err := routePaths(repoRoot, paths)
	if err == nil {
		err = addManual(routes, "")
	}
	if err != nil || !maps.Equal(routes, outputs) {
		t.Errorf("Go matcher differs for %q: %v\n%v\nwant %v", paths, err, routes, outputs)
	}
}

func runRouting(
	t *testing.T, base, head, failure, event string, extraPaths ...string,
) (map[string]string, error) {
	t.Helper()
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	gitCommand(t, dir, "config", "core.quotePath", "true")
	writeFile(t, filepath.Join(dir, "README.md"), "base\n")
	// Use identical content so a remove/add pair is a rename under normal Git detection.
	removed, remove := strings.CutPrefix(base, "remove:")
	if remove {
		writeFile(t, filepath.Join(dir, removed), "head\n")
	}
	baseSHA := commitFixture(t, dir)
	if remove || head != "" {
		if remove {
			if err := os.Remove(filepath.Join(dir, removed)); err != nil {
				t.Fatal(err)
			}
		}
		if head != "" {
			writeFile(t, filepath.Join(dir, head), "head\n")
		}
		for _, path := range extraPaths {
			writeFile(t, filepath.Join(dir, path), "head\n")
		}
		commitFixture(t, dir)
	}
	headSHA := gitCommand(t, dir, "rev-parse", "HEAD")
	paths := gitPaths(t, dir, "diff", "--no-renames", "--name-only", "-z", baseSHA, headSHA)
	for _, name := range []string{
		"route-paths.sh", "e2e-access-paths.txt", "e2e-backup-paths.txt", "e2e-lifecycle-paths.txt", "e2e-seal-paths.txt",
		"e2e-execution-paths.txt", "e2e-fixture-paths.txt", "e2e-selection-paths.txt", "e2e-hardened-paths.txt",
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "hack", "ci", name))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "hack/ci", name), string(data))
	}
	if base == "missing" {
		baseSHA = strings.Repeat("f", 40)
	}
	if base == "initial push" {
		baseSHA = strings.Repeat("0", 40)
		paths = gitPaths(t, dir, "ls-tree", "-r", "--name-only", "-z", headSHA)
	}
	outputPath := filepath.Join(t.TempDir(), "outputs")
	writeFile(t, outputPath, "")
	env := append(os.Environ(), "EVENT_NAME="+event, "GITHUB_SHA="+headSHA, "PR_BASE_SHA="+baseSHA,
		"PR_HEAD_SHA="+headSHA, "PUSH_BEFORE_SHA="+baseSHA, "GITHUB_OUTPUT="+outputPath)
	for _, key := range routingKeys {
		if strings.HasPrefix(key, "manual_") {
			env = append(env, strings.ToUpper(key)+"=false")
		}
	}
	failureMarker := ""
	if failure != "" {
		binDir := t.TempDir()
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bashPath, err := exec.LookPath("bash")
		if err != nil {
			t.Fatal(err)
		}
		failureMarker = filepath.Join(binDir, "injected-command")
		wrapper := "#!" + bashPath + "\n" + `if [[ "$1" == "$CI_TEST_GIT_FAILURE" ]]; then
  printf '%s\n' "$1" > "$CI_TEST_GIT_FAILURE_MARKER"
  exit 128
fi
exec "$CI_TEST_REAL_GIT" "$@"
`
		path := filepath.Join(binDir, "git")
		writeFile(t, path, wrapper)
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
		env = append(env, "PATH="+binDir+":"+os.Getenv("PATH"),
			"CI_TEST_REAL_GIT="+gitPath, "CI_TEST_GIT_FAILURE="+failure,
			"CI_TEST_GIT_FAILURE_MARKER="+failureMarker)
	}
	var script string
	for _, step := range readWorkflow(t)["changes"].Steps {
		if step.ID == "diff" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("missing change-detection script")
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = env
	log, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("routing failed as expected: %s", log)
	}
	if failureMarker != "" {
		marker, markerErr := os.ReadFile(failureMarker)
		if failure == "fetch" {
			if !os.IsNotExist(markerErr) {
				t.Fatalf("existing base attempted fetch: marker=%q, error=%v", marker, markerErr)
			}
		} else if markerErr != nil || strings.TrimSpace(string(marker)) != failure {
			t.Fatalf("Git %s fault injection was not reached: marker=%q, error=%v", failure, marker, markerErr)
		}
	}
	outputs := readOutputs(t, outputPath)
	if err == nil {
		checkGoRoutes(t, paths, outputs)
	}
	return outputs, err
}

func TestChangeDetectionFailsClosed(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"diff", "cat-file"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			if _, err := runRouting(t, "", "internal/service/backup/new.go", failure, eventPullRequest); err == nil {
				t.Fatal("failed Git command accepted")
			}
		})
	}
	if _, err := runRouting(t, "missing", "", "", eventPullRequest); err == nil {
		t.Fatal("unavailable base accepted")
	}
	if _, err := runRouting(t, "initial push", "", "ls-tree", eventPush); err == nil {
		t.Fatal("failed initial tree listing accepted")
	}
}

func TestChangeDetectionRoutesRealGitDiffs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, base, path, event string
		routes                  []string
	}{
		{"empty diff", "", "", eventPullRequest, nil},
		{"docs", "", "website/content/example.md", eventPullRequest, []string{"docs"}},
		{"scripts", "", ".github/scripts/example.go", eventPullRequest, []string{"workflow"}},
		{"controller", "", "internal/controller/openbaocluster/reconcile.go", eventPullRequest,
			[]string{"go_quality", "go_tests", "security_scan"}},
		{"renamed upgrade", "remove:internal/service/upgrade/old.go", "website/old.go", eventPullRequest,
			[]string{"e2e_upgrade"}},
		{"api migration command", "", "cmd/api-migration/main.go", eventPullRequest,
			[]string{"operator_upgrade_e2e", "go_tests"}},
		{"operator upgrade jwt helper", "", "hack/ci/operator-upgrade-jwt-migration.py", eventPullRequest,
			[]string{"operator_upgrade_e2e"}},
		{"manifest tests", "", "test/manifests/argocd/health_test.go", eventPullRequest, []string{"go_tests"}},
		{"argocd health docs", "", "website/content/docs/configure/argocd-health.md", eventPullRequest,
			[]string{"docs", "go_tests"}},
		{"argocd health script", "", "config/argocd/kubebao.org/OpenBaoCluster/health.lua", eventPullRequest,
			[]string{"go_tests"}},
		{"initial push", "initial push", "", eventPush, []string{"docs"}},
		{"initial push with quoted path", "initial push", "hack/tools/e2e_plan/café.go", eventPush,
			[]string{"workflow", "e2e", "e2e_upgrade"}},
		{"existing base ignores failed fetch", "", "README.md", eventPullRequest, []string{"docs"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			failure := ""
			if test.name == "existing base ignores failed fetch" {
				failure = "fetch"
			}
			outputs, err := runRouting(t, test.base, test.path, failure, test.event)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range routingKeys {
				if outputs[key] != routingTrue && outputs[key] != routingFalse {
					t.Errorf("missing boolean %s", key)
				}
				if test.name == "empty diff" && outputs[key] != routingFalse {
					t.Errorf("empty diff selected %s", key)
				}
			}
			for _, key := range test.routes {
				if outputs[key] != routingTrue {
					t.Errorf("%s not selected", key)
				}
			}
		})
	}
}

func TestSharedExecutionChangesSelectEveryLaneFamily(t *testing.T) {
	for _, path := range []string{
		".github/actions/run-e2e-lane/action.yml",
		".github/actions/prepare-e2e-lane/action.yml",
		".github/actions/load-e2e-image-artifacts/action.yml",
		".github/actions/setup-repo-tools/action.yml",
		"hack/ci/e2e-images.py",
		"hack/ci/e2e_artifacts.py",
		"hack/ci/build-e2e-binaries.sh",
		"hack/ci/configure-e2e-lane.py",
		"hack/ci/e2e-binaries.py",
		"hack/ci/run-e2e.sh",
		"hack/ci/run-e2e.py",
		"hack/ci/summarize-e2e.sh",
		"hack/ci/e2e-execution-paths.txt",
		"hack/tools/e2e_report/main.go",
	} {
		t.Run(path, func(t *testing.T) {
			outputs, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"workflow", "e2e", "e2e_backup", "e2e_upgrade", "e2e_hardened", "e2e_seal"} {
				if outputs[key] != routingTrue {
					t.Fatalf("shared execution change %s does not select %s", path, key)
				}
			}
		})
	}
}

func TestLintInputRouting(t *testing.T) {
	t.Parallel()
	ast := []string{"lint"}
	quality := []string{"lint", "verify-fmt", "tidy-check", "verify-vendor", "verify-generated"}
	for _, test := range []struct {
		path string
		jobs []string
	}{
		{".ast-grep/sgconfig.yml", ast},
		{".ast-grep/rules/reconcile-shape/no-sleep-in-reconcile-path.yml", ast},
		{".ast-grep/rules/generated/architecture-boundary/no-adapter-imports-in-app-layer.yml", ast},
		{".ast-grep/policy/architecture-boundaries.yml", ast},
		{".ast-grep/tests/reconcile-shape/no-sleep-in-reconcile-path-test.yml", ast},
		{".ast-grep/tests/__snapshots__/no-sleep-in-reconcile-path-snapshot.yml", ast},
		{".github/actionlint.yaml", []string{"workflow-lint"}},
		{".golangci.yml", quality},
		{".ast-grep/policy/README.md", nil},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			routing, err := runRouting(t, "normal", test.path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha", prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				results := make(map[string]jobResult, len(plan.Checks))
				for job, required := range plan.Checks {
					want := job == changesJob || slices.Contains(test.jobs, job)
					if required != want {
						t.Errorf("%s: %s required = %t, want %t", head, job, required, want)
					}
					results[job] = jobResult{"skipped"}
					if want {
						results[job] = jobResult{"success"}
					}
				}
				if err := validateResults(plan, "sha", results); err != nil {
					t.Fatal(err)
				}
				for _, job := range test.jobs {
					results[job] = jobResult{"skipped"}
					if err := validateResults(plan, "sha", results); err == nil {
						t.Errorf("%s: gate accepted skipped %s", head, job)
					}
					results[job] = jobResult{"success"}
				}
			}
		})
	}
}

func TestMixedLintInputRouting(t *testing.T) {
	t.Parallel()
	// Release notes also require docs and repository-specific upgrade qualification.
	const path = "release-notes/0.5.0.md"
	base, err := runRouting(t, "normal", path, "", eventPullRequest)
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := runRouting(t, "normal", path, "", eventPullRequest, ".ast-grep/sgconfig.yml", ".github/actionlint.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, head := range []string{"owner/repo", "fork/repo"} {
		want, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha", prEvent(head), base)
		if err != nil {
			t.Fatal(err)
		}
		want.Checks["lint"] = true
		want.Checks["workflow-lint"] = true
		got, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha", prEvent(head), mixed)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got.Checks, want.Checks) {
			t.Errorf("%s: mixed checks = %v, want %v", head, got.Checks, want.Checks)
		}
	}
}

func TestSecurityPolicyChangesRequireSecurityChecks(t *testing.T) {
	t.Parallel()
	const (
		jobSuccess = "success"
		jobSkipped = "skipped"
	)
	for _, path := range []string{
		".semgrep/rules/example.yaml",
		".semgrep/tests/example.go",
		".semgrepignore",
		".govulnignore",
		"osv-scanner.toml",
		"hack/security/osv/go-tuf.toml",
		"hack/security/osv/vendor-github.toml",
		".trivyignore",
		".trivy.yaml",
		".github/workflows/example.yml",
		".github/actions/example/action.yml",
		".github/scripts/example.go",
		".github/dependabot.yml",
		".github/dependency-review-config.yml",
		"test/e2e/images/pykmip-server/requirements.txt",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			routing, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha",
					prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				if !plan.Checks["security"] {
					t.Fatalf("policy change %s from %s does not require security checks", path, head)
				}
				results := make(map[string]jobResult, len(plan.Checks))
				for job, required := range plan.Checks {
					result := jobSkipped
					if required {
						result = jobSuccess
					}
					results[job] = jobResult{Result: result}
				}
				if err := validateResults(plan, "sha", results); err != nil {
					t.Fatal(err)
				}
				results["security"] = jobResult{Result: jobSkipped}
				if err := validateResults(plan, "sha", results); err == nil || !strings.Contains(err.Error(), "security:") {
					t.Fatalf("skipped security checks accepted for %s from %s: %v", path, head, err)
				}
			}
		})
	}
}

// Every input of the image scans and license checks must select them, and a required job must not be skipped.
func TestScannerInputRouting(t *testing.T) {
	t.Parallel()
	const (
		security = "security"
		licenses = "dependency-licenses"
		images   = "security-image"
		fixture  = ".semgrep/tests/go/example.go"
		docs     = "website/content/example.md"
	)
	scanners := []string{security, licenses, images}
	policy := scanners[:2]
	for _, test := range []struct {
		paths, jobs []string
	}{
		{[]string{"api/v1alpha1/example_types.go"}, scanners},
		{[]string{"api/v1alpha1/zz_generated.deepcopy.go"}, scanners},
		{[]string{"internal/example.go"}, scanners},
		{[]string{"cmd/bao-probe/main.go"}, scanners},
		{[]string{"cmd/api-migration/main.go"}, scanners},
		{[]string{"vendor/modules.txt"}, scanners},
		{[]string{"Dockerfile.init"}, scanners},
		{[]string{"mk/development.mk"}, scanners},
		{[]string{"hack/dev/tool-versions.env"}, scanners},
		{[]string{".trivyignore"}, scanners},
		{[]string{".github/actions/setup-trivy/action.yml"}, scanners},
		{[]string{".github/actions/setup-docker-mirror/action.yml"}, scanners},
		{[]string{".dockerignore"}, []string{images}},
		// The image scans do not read these files.
		{[]string{"api/stability/v1alpha1.yaml"}, policy},
		{[]string{".trivy.yaml"}, policy},
		{[]string{".github/actions/setup-docker-mirror/buildkitd.toml"}, policy},
		// Rule fixtures need the job that tests the rules. They are not part of a shipped program.
		{[]string{fixture}, []string{security}},
		{[]string{fixture, docs}, []string{security}},
		{[]string{docs}, nil},
		{[]string{".semgrep/rules/go/example.yml"}, policy},
		{[]string{".semgrep/README.md"}, policy},
		{[]string{".semgrep/shared/config.yml"}, policy},
		{[]string{".semgrep/tests2/go/example.go"}, policy},
		{[]string{".semgrep/test/go/example.go"}, policy},
		{[]string{".semgrep/tes"}, policy},
		{[]string{".semgrep/tests"}, policy},
		{[]string{fixture, ".semgrep/shared/config.yml"}, policy},
		{[]string{fixture, ".semgrep/rules/go/example.yml"}, policy},
		{[]string{fixture, ".semgrepignore"}, policy},
		{[]string{fixture, ".dockerignore"}, []string{security, images}},
		{[]string{fixture, "api/v1alpha1/example_types.go"}, scanners},
	} {
		t.Run(strings.Join(test.paths, " "), func(t *testing.T) {
			t.Parallel()
			routing, err := runRouting(t, "normal", test.paths[0], "", eventPullRequest, test.paths[1:]...)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha", prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				for _, job := range scanners {
					want := slices.Contains(test.jobs, job)
					if plan.Checks[job] != want {
						t.Errorf("%s: %s required = %t, want %t", head, job, plan.Checks[job], want)
					}
					results := successfulResults(plan)
					results[job] = jobResult{"skipped"}
					if err := validateResults(plan, "sha", results); (err != nil) != want {
						t.Errorf("%s: gate with skipped %s: %v", head, job, err)
					}
				}
			}
		})
	}
}

// The license targets must check each shipped program as its release build compiles it, and report every failure.
func TestLicenseTargetsCoverShippedPrograms(t *testing.T) {
	t.Parallel()
	matches := func(file, pattern string) []string {
		data, err := os.ReadFile(filepath.Join(repoRoot, file))
		if err != nil {
			t.Fatal(err)
		}
		groups := regexp.MustCompile(pattern).FindAllStringSubmatch(string(data), -1)
		if len(groups) == 0 {
			t.Fatalf("%s no longer matches %s", file, pattern)
		}
		found := make([]string, len(groups))
		for i, group := range groups {
			found[i] = group[1]
		}
		return found
	}
	const cli = "./cmd/api-migration"
	want := map[string][]string{}
	for _, platform := range strings.Split(matches(".github/workflows/reusable-build.yml", `platforms: (\S+)`)[0], ",") {
		for _, dockerfile := range []string{"Dockerfile", "Dockerfile.init", "Dockerfile.backup", "Dockerfile.upgrade"} {
			for _, program := range matches(dockerfile, `go build .* (?:\./)?(cmd/\S+)`) {
				want[platform] = append(want[platform], "./"+strings.TrimSuffix(program, "/main.go"))
			}
		}
	}
	for _, platform := range strings.Fields(matches("hack/ci/build-api-migration.sh", `for platform in (.+); do`)[0]) {
		want[platform] = append(want[platform], cli)
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	tool, log, report := filepath.Join(dir, "go-licenses"), filepath.Join(dir, "log"), filepath.Join(dir, "license report")
	writeFile(t, tool, `#!/bin/sh
echo "$GOOS/$GOARCH $CGO_ENABLED $GOFLAGS $GOROOT $*" >> "$LICENSE_LOG"
if [ "$1" = report ]; then printf 'shared,url,MIT\n%s,url,MIT\n' "$GOOS-$GOARCH"; fi
[ "$GOOS/$GOARCH" != "$LICENSE_FAILURE" ] || { echo "failed on $GOOS/$GOARCH" >&2; exit 1; }
`)
	sort, err := exec.LookPath("sort")
	if err != nil {
		t.Fatal(err)
	}
	// A failing sort -u -o file file can leave part of the output in the file.
	writeFile(t, filepath.Join(dir, "sort"), `#!/bin/sh
if [ "$LICENSE_FAILURE" = sort ]; then echo partial > "$3"; exit 2; fi
exec "`+sort+`" "$@"
`)
	for _, name := range []string{tool, filepath.Join(dir, "sort")} {
		if err := os.Chmod(name, 0755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(target, failure string) (string, error) {
		// The old-file options keep Make from installing the real tool or refreshing vendor/.
		cmd := exec.Command("make", "-o", "go-licenses", "-o", "verify-vendor", target,
			"GO_LICENSES="+tool, "LICENSE_REPORT_DIR="+report)
		cmd.Dir = repoRoot
		// Go sets GOROOT for its tests, which would hide a target that does not set it.
		cmd.Env = append(os.Environ(), "GOPROXY=off", "GOROOT=", "CGO_ENABLED=1",
			"LICENSE_LOG="+log, "LICENSE_FAILURE="+failure, "PATH="+dir+":"+os.Getenv("PATH"))
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	for _, target := range []string{"license-check", "license-report"} {
		writeFile(t, log, "")
		if output, err := run(target, ""); err != nil {
			t.Fatalf("%s: %v\n%s", target, err, output)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for line := range strings.Lines(string(data)) {
			platform, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
			settings := "0 -mod=vendor " + strings.TrimSpace(string(goroot)) + " " + strings.TrimPrefix(target, "license-") + " "
			if !strings.HasPrefix(rest, settings) {
				t.Errorf("%s on %s runs with %q, want %q", target, platform, rest, settings)
			}
			for _, argument := range strings.Fields(rest) {
				if strings.HasPrefix(argument, "./") {
					got[platform] = append(got[platform], argument)
				}
			}
		}
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("%s covers %v, want %v", target, got, want)
		}
		for platform := range want {
			if output, err := run(target, platform); err == nil {
				t.Errorf("%s accepts a failure on %s:\n%s", target, platform, output)
			}
		}
	}

	// A failure must leave the previous report, or none, and only remove the temporary file of its own run.
	const (
		rows   = "darwin-arm64,url,MIT\nlinux-amd64,url,MIT\nlinux-arm64,url,MIT\nshared,url,MIT\n"
		csv    = "go-licenses-report.csv"
		stderr = "go-licenses-report.stderr.log"
		other  = csv + ".other"
	)
	for _, previous := range []string{"", "previous\n"} {
		for _, failure := range append(slices.Sorted(maps.Keys(want)), "sort", "") {
			report = filepath.Join(t.TempDir(), "license report")
			files := map[string]string{other: "other\n"}
			if previous != "" {
				files[csv] = previous
			}
			for name, content := range files {
				writeFile(t, filepath.Join(report, name), content)
			}
			output, err := run("license-report", failure)
			if (err != nil) != (failure != "") {
				t.Errorf("failure %q: %v\n%s", failure, err, output)
			}
			files[stderr] = ""
			if failure == "" {
				files[csv] = rows
			} else if want[failure] != nil {
				files[stderr] = "failed on " + failure + "\n"
			}
			if got := readFiles(t, report); !maps.Equal(got, files) {
				t.Errorf("failure %q after report %q leaves %q, want %q", failure, previous, got, files)
			}
		}
	}
}

// The report must never end up inside a directory at its path, whenever the directory or a link to one appears.
func TestLicenseReportRejectsDirectory(t *testing.T) {
	t.Parallel()
	for name, create := range map[string]string{
		"directory": `mkdir -p "$REPORT" && echo kept > "$REPORT/kept"`,
		"link":      `mkdir -p "$TARGET" "${REPORT%/*}" && echo kept > "$TARGET/kept" && ln -s "$TARGET" "$REPORT"`,
	} {
		for _, when := range []string{"before", "scan", "replace"} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				target := filepath.Join(dir, "target")
				tool, report := filepath.Join(dir, "go-licenses"), filepath.Join(dir, "license report", "go-licenses-report.csv")
				python, err := exec.LookPath("python3")
				if err != nil {
					t.Fatal(err)
				}
				// The stand-ins create the directory during the last scan, or after the last check in the recipe.
				for path, script := range map[string]string{
					tool:                          `echo row,url,MIT; [ "$WHEN $GOOS" != "scan darwin" ] || eval "$CREATE"`,
					filepath.Join(dir, "python3"): `[ "$WHEN" != replace ] || eval "$CREATE"; exec "$PYTHON" "$@"`,
				} {
					writeFile(t, path, "#!/bin/sh\n"+script+"\n")
					if err := os.Chmod(path, 0755); err != nil {
						t.Fatal(err)
					}
				}
				run := func(name string, args ...string) (string, error) {
					cmd := exec.Command(name, args...)
					cmd.Dir = repoRoot
					cmd.Env = append(os.Environ(), "GOPROXY=off", "REPORT="+report, "TARGET="+target, "WHEN="+when,
						"CREATE="+create, "PYTHON="+python, "PATH="+dir+":"+os.Getenv("PATH"))
					output, err := cmd.CombinedOutput()
					return string(output), err
				}
				if when == "before" {
					if output, err := run("sh", "-c", create); err != nil {
						t.Fatalf("%v\n%s", err, output)
					}
				}
				output, err := run("make", "-o", "go-licenses", "-o", "verify-vendor", "license-report",
					"GO_LICENSES="+tool, "LICENSE_REPORT_DIR="+filepath.Dir(report))
				kept := report
				if name == "link" {
					kept = target
				}
				if name == "link" && when == "replace" {
					// Replacing the link itself is correct. Its target must not change.
					if data, readErr := os.ReadFile(report); err != nil || readErr != nil || string(data) != "row,url,MIT\n" {
						t.Errorf("report = %q, %v; license-report: %v\n%s", data, readErr, err, output)
					}
				} else if err == nil || !strings.Contains(output, report) ||
					!strings.Contains(strings.ToLower(output), "is a directory") {
					t.Errorf("license-report: %v\n%s", err, output)
				}
				if got := readFiles(t, kept); !maps.Equal(got, map[string]string{"kept": "kept\n"}) {
					t.Errorf("the directory contains %q", got)
				}
				if left, err := filepath.Glob(report + ".*"); err != nil || len(left) != 0 {
					t.Errorf("temporary files remain: %q, %v", left, err)
				}
			})
		}
	}
}

func TestOSVPolicyChangesRequireVendorVerification(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"osv-scanner.toml",
		"hack/security/osv/go-tuf.toml",
		"hack/security/osv/vendor-github.toml",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			routing, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha",
					prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				if !plan.Checks["verify-vendor"] {
					t.Fatalf("OSV policy change %s from %s does not require vendor verification", path, head)
				}
			}
		})
	}
}

type plannedLane struct {
	ID    string   `json:"id"`
	Cases []string `json:"expected_case_ids"`
}

func matrixPlanner(t *testing.T) func(checkPlan) []plannedLane {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	planner := filepath.Join(t.TempDir(), "e2e_plan")
	cmd := exec.Command("go", "build", "-mod=vendor", "-o", planner, "./hack/tools/e2e_plan")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build E2E planner: %v\n%s", err, output)
	}
	return func(plan checkPlan) []plannedLane {
		t.Helper()
		planPath := filepath.Join(t.TempDir(), "plan.json")
		if err := writeJSON(planPath, plan); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(planner, "--ci-plan", planPath, "--sha", "tested-sha")
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("plan E2E lanes: %v\n%s", err, output)
		}
		var matrix struct {
			Include []plannedLane `json:"include"`
		}
		if err := json.Unmarshal(output, &matrix); err != nil {
			t.Fatal(err)
		}
		return matrix.Include
	}
}

func lanePlanner(t *testing.T) func(checkPlan) []string {
	t.Helper()
	matrix := matrixPlanner(t)
	return func(plan checkPlan) []string {
		rows := matrix(plan)
		lanes := make([]string, 0, len(rows))
		for _, row := range rows {
			lanes = append(lanes, row.ID)
		}
		return lanes
	}
}

func TestSharedSelectionChangesSelectEveryLaneFamily(t *testing.T) {
	plannedLanes := lanePlanner(t)
	for _, path := range []string{
		"hack/ci/create-network-kind.sh",
		"hack/ci/delete-network-kind.sh",
		"hack/tools/e2e_plan/main.go",
		"hack/tools/e2e_plan/selection.go",
		"hack/tools/e2e_plan/selection_test.go",
		"hack/tools/e2e_manifest/main.go",
		"hack/tools/e2e_report/main.go",
		"hack/tools/e2e_report/selection.go",
		"hack/tools/e2e_report/selection_test.go",
		"test/e2e/suites.yaml",
		"hack/ci/e2e-selection-paths.txt",
		"hack/ci/route-paths.sh",
	} {
		t.Run(path, func(t *testing.T) {
			routing, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"workflow", "e2e", "e2e_backup", "e2e_upgrade", "e2e_hardened", "e2e_seal"} {
				if routing[key] != routingTrue {
					t.Errorf("shared selection change %s does not select %s", path, key)
				}
			}
			plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "tested-sha",
				prEvent("owner/repo"), routing)
			if err != nil {
				t.Fatal(err)
			}
			if plan.E2E.Full || plan.E2E.IncludePentest != (path == "test/e2e/suites.yaml") {
				t.Fatal("shared selection paths must retain their automatic PR coverage")
			}
			if path == "hack/ci/route-paths.sh" && !plan.Checks["api-contract"] {
				t.Fatal("matcher changes must run the API contract routing tests")
			}
			lanes := plannedLanes(plan)
			want := "core,controller-jwt,security,backup-restore,restore-tests,upgrade-rolling," +
				"upgrade-operation-lock,upgrade-gateway,hardened,hsm,networking"
			if strings.Join(lanes, ",") != want {
				t.Fatalf("shared selection change planned %v, want all automatic lanes", lanes)
			}
			forkPlan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "tested-sha",
				prEvent("fork/repo"), routing)
			if err != nil {
				t.Fatal(err)
			}
			for _, job := range []string{"build-e2e-images", "operator-upgrade-e2e", "e2e"} {
				if forkPlan.Checks[job] {
					t.Fatalf("shared selection change must not select %s on a fork PR", job)
				}
			}
		})
	}
}

func TestChangesSelectOwningLaneFamily(t *testing.T) {
	const (
		core               = "core,controller-jwt,security,"
		backup             = "backup-restore,restore-tests,"
		upgrade            = "upgrade-rolling,upgrade-operation-lock,upgrade-gateway,"
		defaultLanes       = core + "networking"
		upgradeLanes       = core + upgrade + "networking"
		bootstrapLanes     = core + backup + upgrade + "networking"
		bootstrapSealLanes = core + backup + upgrade + "hsm,networking"
	)
	plannedLanes := lanePlanner(t)
	for _, test := range []struct {
		path, lanes string
	}{
		{"internal/service/init/manager_reconcile.go", bootstrapLanes},
		{"internal/port/initmanager/initmanager.go", bootstrapLanes},
		{"internal/adapter/openbao/client_health.go", bootstrapLanes},
		{"internal/port/openbao/k8slabels.go", bootstrapLanes},
		{"internal/platform/resourceownership/self_init.go", bootstrapLanes},
		{"cmd/bao-config-init/render.go", bootstrapLanes},
		{"internal/adapter/config/selfinit_render.go", bootstrapSealLanes},
		{"internal/adapter/config/builder.go", bootstrapSealLanes},
		{"internal/service/bootstrap/config.go", bootstrapSealLanes},
		{"internal/service/bootstrap/unseal_validation.go", core + "hsm,networking"},
		{"hack/ci/e2e-lifecycle-paths.txt", bootstrapLanes},
		{"internal/adapter/openbao/client.go", defaultLanes},
		{"test/e2e/restore_minimal_helpers.go", core + backup + "networking"},
		{"test/e2e/backup_observation.go", core + backup + "networking"},
		{"test/e2e/upgrade_gateway_test.go", upgradeLanes},
		{"test/e2e/upgrade_operation_lock_test.go", upgradeLanes},
		{"test/e2e/upgrade_rolling_execution_test.go", upgradeLanes},
		{"test/e2e/upgrade_snapshot_test.go", upgradeLanes},
		{"test/e2e/upgrade_strategies_test.go", upgradeLanes},
		{"test/e2e/upgrade_version_boundary_test.go", upgradeLanes},
		{"test/e2e/Upgrade_Gateway_test.go", upgradeLanes},
		{"test/e2e/Upgrade_Rolling_Execution_test.go", upgradeLanes},
		{"test/e2e/Upgrade_Version_Boundary_test.go", upgradeLanes},
		{"test/e2e/Upgrade_Café_test.go", upgradeLanes},
		{"test/e2e/Upgrade__test.go", upgradeLanes},
		{"test/e2e/Upgrade_nested/Other_test.go", defaultLanes},
		{"test/e2e/e2e_versions.go", upgradeLanes},
		{"test/e2e/operator_helpers.go", upgradeLanes},
		{"test/e2e/pod_finalizer_test.go", upgradeLanes},
		{"test/e2e/upgrade_fixture.go", upgradeLanes},
		{"test/e2e/upgrade_probe_observation_test.go", upgradeLanes},
		{"test/e2e/upgradeversions/versions.go", upgradeLanes},
		{"internal/port/workload/upgrade_compatibility.go", bootstrapLanes},
		{"internal/service/workload/handoff.go", bootstrapLanes},
		{"cmd/controller/check_upgrade.go", core + upgrade + "hardened,networking"},
		{"internal/app/openbaocluster/check_upgrade.go", core + upgrade + "hardened,networking"},
		{"internal/port/workload/revision.go", upgradeLanes},
		{"internal/port/workload/strategy.go", upgradeLanes},
		{"internal/port/workload/topology.go", upgradeLanes},
		{"internal/port/workload/voter_rollout.go", upgradeLanes},
		{"internal/port/workload/probes.go", defaultLanes},
		{"test/e2e/upgrade_versions_contract_test.go", defaultLanes},
		{"test/e2e/upgrade_gateway_observation_contract_test.go", defaultLanes},
	} {
		t.Run(test.path, func(t *testing.T) {
			routing, err := runRouting(t, "normal", test.path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			if routing["e2e"] != routingTrue {
				t.Fatal("expected the change to select E2E tests")
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "tested-sha",
					prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				preflight := test.path == "cmd/controller/check_upgrade.go" ||
					test.path == "internal/app/openbaocluster/check_upgrade.go"
				if plan.E2E.Full || plan.E2E.IncludePentest != preflight {
					t.Fatalf("unexpected PR selector for %s (full=%t, pentest=%t)", test.path, plan.E2E.Full, plan.E2E.IncludePentest)
				}
				if lanes := plannedLanes(plan); strings.Join(lanes, ",") != test.lanes {
					t.Fatalf("PR from %s planned %v, want %s", head, lanes, test.lanes)
				}
			}
		})
	}
}

func TestOperatorUpgradeToolsSelectOwningGate(t *testing.T) {
	for _, path := range []string{
		"hack/ci/operator-upgrade-e2e.sh",
		"hack/ci/operator-upgrade-baseline.py",
		"hack/ci/test-operator-upgrade-e2e.sh",
		"hack/ci/test_e2e_operator_upgrade_baseline.py",
	} {
		t.Run(path, func(t *testing.T) {
			routing, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			if routing["operator_upgrade_e2e"] != routingTrue {
				t.Fatalf("upgrade qualification change %s must select the operator-upgrade gate", path)
			}
			plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "tested-sha",
				prEvent("owner/repo"), routing)
			if err != nil {
				t.Fatal(err)
			}
			if !plan.Checks["operator-upgrade-e2e"] {
				t.Fatal("operator-upgrade qualification must be required for same-repository tool changes")
			}
		})
	}
}

func TestFixtureContractChangesSelectSupportTestsOnTrustedAndForkPRs(t *testing.T) {
	for _, path := range []string{
		"test/e2e/fixture_contract_test.go",
		"test/e2e/backup_observation_contract_test.go",
	} {
		t.Run(path, func(t *testing.T) {
			routing, err := runRouting(t, "normal", path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{"owner/repo", "fork/repo"} {
				t.Run(head, func(t *testing.T) {
					plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "tested-sha",
						prEvent(head), routing)
					if err != nil {
						t.Fatal(err)
					}
					for _, job := range []string{"test-unit", "test-integration"} {
						if !plan.Checks[job] {
							t.Errorf("contract test change must select %s", job)
						}
					}
					if head == "fork/repo" {
						for _, job := range []string{"build-artifacts", "build-e2e-image-artifacts", "e2e-matrix",
							"fork-e2e", "fork-operator-upgrade-e2e"} {
							if !plan.Checks[job] {
								t.Errorf("contract test change must select fork qualification %s", job)
							}
						}
						for _, job := range []string{"build-e2e-images", "operator-upgrade-e2e", "e2e"} {
							if plan.Checks[job] {
								t.Errorf("contract test change must not select %s on a fork PR", job)
							}
						}
					}
				})
			}
		})
	}
}
