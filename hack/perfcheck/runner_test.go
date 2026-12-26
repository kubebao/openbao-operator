package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fakeLifecycle(t *testing.T) (options, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TRACE", filepath.Join(root, "trace"))
	t.Setenv("FAULT", "")
	opts := defaultOptions("capture")
	opts.MakeBin = filepath.Join(root, "custom make")
	opts.ArtifactDir = filepath.Join(root, "dist", "perf")
	opts.CleanupTimeout = 5 * time.Second
	require.NoError(t, os.WriteFile(opts.MakeBin, []byte(`#!/bin/sh
set -eu
printf '%s %s %s %s\n' "$1" "$KIND_CLUSTER" "$E2E_RUN_ID" "$KUBECONFIG" >> "$TRACE"
case "$1" in
  setup-test-e2e)
    [ "$FAULT" != collision ] || exit 16
    if [ "$FAULT" = deadline ] || [ "$FAULT" = deadline-before-handoff ]; then
      trap 'echo interrupted >> "$TRACE"; exit 18' TERM
      if [ "$FAULT" = deadline ]; then
        : > "$KUBECONFIG.owner"
      fi
      while :; do sleep 0.02; done
    fi ;;
  cleanup-test-e2e)
    [ "$FAULT" != cleanup ] || exit 19 ;;
esac
`), 0o700))
	return opts, filepath.Join(root, "trace")
}

func TestKindVersionExcludesProviderDiagnostics(t *testing.T) {
	opts := defaultOptions("capture")
	opts.KindBin = filepath.Join(t.TempDir(), "kind")
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", "docker")
	require.NoError(t, os.WriteFile(opts.KindBin, []byte(`#!/bin/sh
[ "$*" = version ] || exit 91
echo "using $KIND_EXPERIMENTAL_PROVIDER due to KIND_EXPERIMENTAL_PROVIDER" >&2
echo "kind v0.33.0"
exit "$TEST_KIND_EXIT"
`), 0o700))
	t.Setenv("TEST_KIND_EXIT", "0")
	require.Equal(t, "kind v0.33.0", collectRunEnvironment(opts, "sample").KindVersion)

	t.Setenv("TEST_KIND_EXIT", "42")
	_, err := runCommand(t.Context(), nil, opts.KindBin, "version")
	require.ErrorContains(t, err, "exit status 42")
	require.ErrorContains(t, err, "using docker due to KIND_EXPERIMENTAL_PROVIDER")
	require.ErrorContains(t, err, "kind v0.33.0")
}

func TestKindHandoff(t *testing.T) {
	opts, trace := fakeLifecycle(t)
	cluster := clusterNameForScenario("lifecycle", 1)
	require.NotEqual(t, cluster, clusterNameForScenario("lifecycle", 1))
	config := kindRunEnv(opts, cluster)["KUBECONFIG"]
	require.Equal(t, filepath.Dir(trace), filepath.Dir(config))
	require.NotContains(t, config, opts.ArtifactDir)
	require.NoError(t, setupKindCluster(opts, cluster))
	_, err := runScenarioTests(t.Context(), opts, cluster, scenarioSpec{}, sampleDocument{}, opts.ArtifactDir)
	require.NoError(t, err)
	t.Setenv("FAULT", "cleanup")
	require.ErrorContains(t, cleanupKindCluster(opts, cluster), "exit status 19")
	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	suffix := " " + cluster + " " + cluster + " " + config + "\n"
	require.Equal(t, "setup-test-e2e"+suffix+"test-e2e-ci"+suffix+"cleanup-test-e2e"+suffix, string(data))
}

func TestKindSetupDeadlineAndConflict(t *testing.T) {
	for _, fault := range []string{"deadline", "deadline-before-handoff", "collision"} {
		t.Run(fault, func(t *testing.T) {
			opts, trace := fakeLifecycle(t)
			opts.ClusterTimeout = time.Second
			if fault == "deadline-before-handoff" {
				// A zero WaitDelay must still forward SIGTERM to Make.
				opts.CleanupTimeout = 0
			}
			t.Setenv("FAULT", fault)
			cluster := clusterNameForScenario("test", 1)
			cleanup, err := prepareScenarioSample(opts, scenarioSpec{}, cluster)
			require.Error(t, err)
			require.False(t, cleanup)
			data, err := os.ReadFile(trace)
			require.NoError(t, err)
			if fault != "collision" {
				require.Contains(t, string(data), "interrupted\n")
			}
			if fault == "deadline" {
				require.Contains(t, string(data), "interrupted\ncleanup-test-e2e "+cluster)
			} else {
				require.NotContains(t, string(data), "cleanup-test-e2e")
			}
			// Even a receipt at the requested path must not confer ownership.
			receipt := kindRunEnv(opts, cluster)["KUBECONFIG"] + ".owner"
			require.NoError(t, os.WriteFile(receipt, []byte("prior"), 0o600))
			require.Error(t, setupKindCluster(opts, cluster))
			after, err := os.ReadFile(trace)
			require.NoError(t, err)
			require.Equal(t, data, after)
		})
	}
}
