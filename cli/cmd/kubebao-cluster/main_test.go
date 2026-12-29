package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run the actual entry point in a child so Go's default SIGPIPE handling
// cannot terminate the test process or hide the write error.
func TestClosedOutputPipe(t *testing.T) {
	if cfg := os.Getenv("KUBEBAO_CLUSTER_PIPE_FIXTURE"); cfg != "" {
		os.Args = []string{
			"kubebao-cluster",
			"list",
			"--api-group",
			"kubebao.org",
			"-o",
			os.Getenv("KUBEBAO_CLUSTER_PIPE_FORMAT"),
			"--kubeconfig",
			cfg,
		}
		main()
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/kubebao.org/v1alpha1":
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"kubebao.org/v1alpha1",
                "resources":[{"name":"openbaoclusters","kind":"OpenBaoCluster","namespaced":true}]}`)
		case "/apis/kubebao.org/v1alpha1/namespaces/platform/openbaoclusters":
			_, _ = fmt.Fprint(
				w,
				`{"apiVersion":"kubebao.org/v1alpha1","kind":"OpenBaoClusterList","metadata":{"resourceVersion":"1"},"items":[]}`,
			)
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	cfg := filepath.Join(t.TempDir(), "config")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters:
- name: test
  cluster: {server: %q}
contexts:
- name: test
  context: {cluster: test, namespace: platform}
`, api.URL)
	if err := os.WriteFile(cfg, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			if err = r.Close(); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestClosedOutputPipe$")
			cmd.Env = []string{"KUBEBAO_CLUSTER_PIPE_FIXTURE=" + cfg, "KUBEBAO_CLUSTER_PIPE_FORMAT=" + format}
			cmd.Stdout, cmd.Stderr = w, &stderr
			err = cmd.Run()
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.ExitCode() != 1 || !strings.Contains(stderr.String(), "broken pipe") {
				t.Fatalf("closed stdout: %v %q", err, &stderr)
			}
		})
	}
}
