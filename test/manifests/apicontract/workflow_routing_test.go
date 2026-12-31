package apicontract

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWorkflowChangeRouting(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"hack/ci/release-please/package.json", true},
		{"hack/ci/release-please/package-lock.json", true},
		{"hack/ci/run-release-please-exact.js", true},
		{"hack/ci/test-release-automation.sh", true},
		{"hack/ci/validate-release-as-request.sh", true},
		{"hack/ci/resolve-release-as-override.sh", true},
		{"hack/ci/prepare-release-chart.sh", true},
		{"hack/ci/normalize-spdx-json.sh", true},
		{"hack/ci/test-remove-unpublished-release.sh", true},
		{"hack/ci/verify-post-release.sh", true},
		{"hack/ci/test-post-release.py", true},
		{".github/workflows/release-please.yml", true},
		{".github/actions/setup-repo-tools/action.yml", true},
		{"hack/dev/tool-versions.env", true},
		{"internal/adapter/config/builder.go", false},
		{"website/content/contribute/testing.md", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			outputs := routingForPath(t, tc.path)
			if got, want := outputs["workflow"], strconv.FormatBool(tc.want); got != want {
				t.Fatalf("workflow = %q, want %s", got, want)
			}
		})
	}
}

// Keep Git local and emit one raw path in the format requested by the workflow.
func routingEnv(t *testing.T, output string) []string {
	t.Helper()
	bin := t.TempDir()
	script := `#!/usr/bin/env bash
if [[ "${FAIL_GIT:-}" == "$1" ]]; then exit 23; fi
case "$1" in
  cat-file)
    if [[ "${FAIL_GIT:-}" == fetch && "$3" == 'base^{commit}' ]]; then exit 1; fi
    exit 0 ;;
  fetch) exit 0 ;;
  diff)
    if [[ " $* " != *" -z "* ]]; then
      echo "expected NUL-delimited git diff output" >&2
      exit 1
    fi
    printf '%s\0' "${CHANGED_PATH}" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"EVENT_NAME=pull_request", "GITHUB_SHA=head", "PR_BASE_SHA=base", "PR_HEAD_SHA=head",
		"GITHUB_OUTPUT=" + output, "MANUAL_E2E_REQUESTED=false", "MANUAL_FULL_E2E=false", "MANUAL_BACKUP_E2E=false",
		"MANUAL_UPGRADE_E2E=false", "MANUAL_HARDENED_E2E=false", "MANUAL_SEAL_E2E=false",
	}
}

func routingForPath(t *testing.T, path string) map[string]string {
	t.Helper()
	script := findStep(t, readWorkflow(t, "ci.yml").Jobs["changes"], "Detect chart changes").Run
	outputPath := filepath.Join(t.TempDir(), "outputs")
	env := append(routingEnv(t, outputPath), "CHANGED_PATH="+path, "FAIL_GIT=")
	if output, err := runCommand(t, repositoryRoot(t), env, "bash", "-ec", script); err != nil {
		t.Fatalf("run change detector: %v\n%s", err, output)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	outputs := make(map[string]string)
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok {
			t.Fatalf("invalid change detector output %q", line)
		}
		outputs[key] = value
	}
	return outputs
}
