// Package openbaotest starts disposable OpenBao servers for component tests.
package openbaotest

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Docker reports only the operation, exit status and a recognized stderr symptom.
// Arguments, command output and container logs can contain credentials.
func Docker(t *testing.T, ctx context.Context, root string, args ...string) string {
	t.Helper()
	operation := args[0]
	if operation == "network" {
		operation += " " + args[1]
	}
	if (operation == "rm" || operation == "network rm") && t.Failed() {
		t.Attr("failure", "before cleanup")
	}
	t.Attr("phase", "docker "+operation)
	cmd := exec.CommandContext(ctx, "docker", args...)
	if root != "" {
		cmd.Env = append(os.Environ(), "BAO_DEV_ROOT_TOKEN_ID="+root)
	}
	output, err := cmd.Output()
	if err != nil {
		code, symptom := diagnostic(ctx, err)
		t.Attr("exit", strconv.Itoa(code))
		t.Attr("symptom", symptom)
		t.Fatalf("docker %s failed (exit %d, %s)", operation, code, symptom)
	}
	t.Attr("completed", "docker "+operation)
	return strings.TrimSpace(string(output))
}

var symptoms = []string{
	"cannot connect to the docker daemon", "no space left on device", "too many requests", "toomanyrequests",
	"pull access denied", "manifest unknown", "port is already allocated", "connection refused", "i/o timeout",
	"context deadline exceeded", "permission denied", "error response from daemon",
}

// KnownSymptom limits the evidence stream to fixed descriptions.
func KnownSymptom(value string) bool {
	switch value {
	case "timeout", "cancelled", "command unavailable", "unknown":
		return true
	}
	return slices.Contains(symptoms, value)
}

func diagnostic(ctx context.Context, err error) (int, string) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return -1, "timeout"
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return -1, "cancelled"
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return -1, "command unavailable"
	}
	stderr := strings.ToLower(string(exit.Stderr))
	for _, symptom := range symptoms {
		if strings.Contains(stderr, symptom) {
			return exit.ExitCode(), symptom
		}
	}
	return exit.ExitCode(), "unknown"
}

// StartDev returns the loopback address once the dev server responds to health checks.
func StartDev(t *testing.T, image, root string, dockerOptions ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	args := slices.Concat(
		[]string{"run", "--rm", "-d", "-p", "127.0.0.1::8200", "-e", "BAO_DEV_ROOT_TOKEN_ID", "-e", "SKIP_SETCAP=true"},
		dockerOptions,
		[]string{image, "server", "-dev", "-dev-listen-address=0.0.0.0:8200"},
	)
	id := Docker(t, ctx, root, args...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		Docker(t, ctx, "", "rm", "-f", id)
	})
	address := "http://" + Docker(t, ctx, "", "port", id, "8200/tcp")
	t.Attr("phase", "health")
	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		response, err := client.Get(address + "/v1/sys/health")
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()
		return response.StatusCode == http.StatusOK
	}, 30*time.Second, 200*time.Millisecond)
	t.Attr("completed", "health")
	t.Attr("phase", "assertions")
	return address
}
