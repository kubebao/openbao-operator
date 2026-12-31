package helpers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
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

// Both JWT paths use the same Kubernetes Pod lifecycle. Simulate only
// the API responses here. Each test checks its own dispatch and result.
type executorFixture struct {
	key                    client.ObjectKey
	creates, deletes, logs int
}

func (f *executorFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Path != "/api/v1/namespaces/tenant/pods/"+f.key.Name+"/log" {
		return nil, errors.New("unexpected executor log request")
	}
	f.logs++
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("marker"))}, nil
}

func (f *executorFixture) client(t *testing.T, fault string) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			f.creates++
			f.key = client.ObjectKeyFromObject(obj)
			if fault == "collision" {
				return apierrors.NewAlreadyExists(corev1.Resource("pods"), f.key.Name)
			}
			if fault != "missing UID" {
				obj.SetUID("executor")
			}
			if fault == "unknown create" {
				return errors.New("response lost")
			}
			return nil
		},
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			if key != f.key {
				t.Fatalf("unexpected executor %s", key)
			}
			p := obj.(*corev1.Pod)
			p.Namespace, p.Name, p.UID, p.Status.Phase = key.Namespace, key.Name, "executor", corev1.PodSucceeded
			switch fault {
			case "lost response":
				p.Status.Phase = corev1.PodFailed
			case "replacement":
				p.UID = "foreign"
			}
			if f.logs > 0 {
				switch fault {
				case "replaced during logs":
					p.UID = "foreign"
				case "deleting during logs":
					now := metav1.Now()
					p.DeletionTimestamp = &now
				case "disappeared during logs":
					return apierrors.NewNotFound(corev1.Resource("pods"), key.Name)
				}
			}
			return nil
		},
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			f.deletes++
			guard := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if client.ObjectKeyFromObject(obj) != f.key || guard == nil || guard.UID == nil || *guard.UID != "executor" {
				t.Error("unguarded deletion of executor")
			}
			return nil
		},
	}).Build()
}

func TestJWTMutationExecutor(t *testing.T) {
	for _, name := range []string{"success", "lost response", "collision", "missing UID", "replacement", "unknown create"} {
		t.Run(name, func(t *testing.T) {
			f := &executorFixture{}
			phase, err := RunMutationViaJWT(t.Context(), f.client(t, name), "tenant", "image", "https://unused", "default", "fixture", nil, "true")
			wantDelete := 1
			if name == "collision" || name == "missing UID" || name == "unknown create" {
				wantDelete = 0
			}
			if f.creates != 1 || f.deletes != wantDelete {
				t.Fatalf("creates %d, deletes %d", f.creates, f.deletes)
			}
			want := map[string]corev1.PodPhase{"success": corev1.PodSucceeded, "lost response": corev1.PodFailed}[name]
			if (err == nil) != (want != "") || phase != want {
				t.Fatalf("phase %s, error %v", phase, err)
			}
		})
	}
}

func TestJWTReadExecutor(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deletes, logs int
	}{
		{"success", 1, 1}, {"collision", 0, 0}, {"unknown create", 0, 0}, {"missing UID", 0, 0}, {"replacement", 1, 0},
		{"replaced during logs", 1, 1}, {"deleting during logs", 1, 1}, {"disappeared during logs", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &executorFixture{}
			out, err := RunCommandViaJWT(t.Context(), &rest.Config{Host: "https://executor.invalid", Transport: f}, f.client(t, tc.name), "tenant", "image", "https://unused", "default", "fixture", nil, "bao read fixture")
			if f.creates != 1 || f.deletes != tc.deletes || f.logs != tc.logs {
				t.Errorf("creates %d deletes %d logs %d", f.creates, f.deletes, f.logs)
			}
			if tc.name == "success" {
				if err != nil || out != "marker" {
					t.Fatalf("marker missing: %v", err)
				}
			} else if err == nil || out != "" {
				t.Error("returned unverified executor output")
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
