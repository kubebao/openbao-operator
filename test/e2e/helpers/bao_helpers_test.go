package helpers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestBuildJWTCommandScriptSkipVerify(t *testing.T) {
	t.Parallel()

	script := buildJWTCommandScript(
		"https://tls-lifecycle-0.tls-lifecycle.testing.svc:8200",
		"e2e-test",
		jwtTLSValidationExport(""),
		"bao kv put secret/tls-lifecycle foo=bar", true,
	)

	expectedSubstrings := []string{
		`export BAO_ADDR="https://tls-lifecycle-0.tls-lifecycle.testing.svc:8200"`,
		`export BAO_CLIENT_TIMEOUT="5s"`,
		`export BAO_SKIP_VERIFY=true`,
		`for i in $(seq 1 15); do`,
		`role="e2e-test"`,
		`/bin/sh -eu /tmp/jwt-command.sh`,
		`bao kv put secret/tls-lifecycle foo=bar`,
	}

	for _, substring := range expectedSubstrings {
		if !strings.Contains(script, substring) {
			t.Fatalf("expected generated script to contain %q\nscript:\n%s", substring, script)
		}
	}
}

func TestBuildJWTCommandScriptWithCAValidation(t *testing.T) {
	t.Parallel()

	script := buildJWTCommandScript(
		"https://tls-lifecycle-0.tls-lifecycle.testing.svc:8200",
		"e2e-test",
		jwtTLSValidationExport("tls-lifecycle-tls-ca"),
		"echo first\necho second", true,
	)

	if !strings.Contains(script, `export BAO_CACERT=/var/run/secrets/openbao-ca/ca.crt`) {
		t.Fatalf("expected generated script to export BAO_CACERT\nscript:\n%s", script)
	}
	if strings.Contains(script, "BAO_SKIP_VERIFY") {
		t.Fatalf("expected generated CA-validated script not to disable TLS verification\nscript:\n%s", script)
	}
	if !strings.Contains(script, "echo first\necho second") {
		t.Fatalf("expected generated script to preserve the command body\nscript:\n%s", script)
	}
}

func TestJWTMutationStopsAfterOneDispatch(t *testing.T) {
	dir := t.TempDir()
	// The first login fails. The simulated write commits, then returns an error.
	script := buildJWTCommandScript("https://unused", "fixture", jwtTLSValidationExport(""), `
test "$BAO_MAX_RETRIES" = 0
echo sent >> dispatched
exit 9`, false)
	script = strings.ReplaceAll(script, "/tmp/jwt-command.sh", "./jwt-command.sh")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", `
sleep() { :; }
bao() {
	if [ "$1" = status ]; then return 0; fi
	if [ ! -f first ]; then touch first; return 1; fi
	echo fixture
}
`+script)
	cmd.Dir = dir
	if err := cmd.Run(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 9 {
		t.Fatalf("expected the command failure after a retried login, got %v", err)
	}
	sent, err := os.ReadFile(filepath.Join(dir, "dispatched"))
	if err != nil || string(sent) != "sent\n" {
		t.Fatalf("dispatch log %q, err %v", sent, err)
	}
}

func TestJWTMutationExecutor(t *testing.T) {
	for _, name := range []string{"success", "lost response", "collision", "missing UID", "replacement"} {
		t.Run(name, func(t *testing.T) {
			creates, deletes := 0, 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					creates++
					if name == "collision" {
						return errors.New("already exists")
					}
					if name != "missing UID" {
						obj.SetUID("executor")
					}
					return nil
				},
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					obj.SetUID("executor")
					if name == "replacement" {
						obj.SetUID("foreign")
					}
					pod := obj.(*corev1.Pod)
					pod.Status.Phase = corev1.PodSucceeded
					if name == "lost response" {
						pod.Status.Phase = corev1.PodFailed
					}
					return nil
				},
				Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, opts ...client.DeleteOption) error {
					deletes++
					guard := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if guard == nil || guard.UID == nil || *guard.UID != "executor" {
						t.Fatal("cleanup not bound to executor")
					}
					return nil
				},
			}).Build()
			phase, err := RunMutationViaJWT(t.Context(), c, "tenant", "image", "https://unused", "default", "fixture", nil, "true")
			wantDelete := 1
			if name == "collision" || name == "missing UID" {
				wantDelete = 0
			}
			if creates != 1 || deletes != wantDelete {
				t.Fatalf("creates %d, deletes %d", creates, deletes)
			}
			want := map[string]corev1.PodPhase{"success": corev1.PodSucceeded, "lost response": corev1.PodFailed}[name]
			if (err == nil) != (want != "") || phase != want {
				t.Fatalf("phase %s, error %v", phase, err)
			}
		})
	}
}

func TestExtractJWTCommandOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		logs string
		want string
	}{
		{
			name: "returns plain output unchanged",
			logs: "bar",
			want: "bar",
		},
		{
			name: "strips attempt prefix from successful first try",
			logs: "Attempt 1/15...\nbar\n",
			want: "bar",
		},
		{
			name: "returns output from last successful attempt",
			logs: strings.Join([]string{
				"Attempt 1/15...",
				"JWT login not ready yet",
				"Error writing data to auth/jwt-operator/login: context deadline exceeded",
				"Attempt 2/15...",
				"line one",
				"line two",
			}, "\n"),
			want: "line one\nline two",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := extractJWTCommandOutput(tt.logs); got != tt.want {
				t.Fatalf("extractJWTCommandOutput() = %q, want %q", got, tt.want)
			}
		})
	}
}
