package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kubebao/openbao-operator-cli/clikit"
)

func direct(ctx context.Context, args []string, out, diagnostics io.Writer) int {
	return Execute(ctx, clikit.Invocation{Mode: clikit.Run, Extension: "cluster"}, args, out, diagnostics)
}

func hosted(ctx context.Context, executable string, args []string, out, diagnostics io.Writer) int {
	entry := "kubebao"
	if executable == "kubectl-kubebao" {
		entry = "kubectl"
	}
	return Execute(
		ctx,
		clikit.Invocation{Mode: clikit.Run, Entry: entry, Extension: "cluster", Display: clikit.Display{Color: "auto"}},
		args,
		out,
		diagnostics,
	)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("output unavailable")
}

func decodeReport[T any](t *testing.T, raw, command string, exit int) T {
	t.Helper()
	var result T
	var common struct {
		envelope
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("%s invalid JSON: %v", command, err)
	}
	version := "v1"
	compact := command == "cluster list" || command == "cluster status"
	if compact || command == "cluster check" {
		version = "v2"
	}
	if err := json.Unmarshal([]byte(raw), &common); err != nil || common.SchemaVersion != version || common.Command != command ||
		common.ExitCode != exit || common.ResultCode == "" || common.Reason == "" || strings.ContainsAny(common.Reason, " .") ||
		common.StartedAt.IsZero() || common.CompletedAt.Before(common.StartedAt) || (common.Findings == nil) != compact ||
		common.MissingEvidence == nil || common.Collection == nil || common.Target.Context != "fixture" || strings.Contains(raw, "\x1b") {
		t.Fatalf("%s invalid common result: %v %s", command, err, raw)
	}
	return result
}

func TestHelpAndCompletionPreserveSelectionWithoutAccess(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"kubebao", "kubectl"} {
		inv := targetInvocation(entry, "kubebao.org")
		inv.Target.Name = "prod"
		inv.Target.Binding = bytes.Replace(inv.Target.Binding, []byte(`"name":"prod"`), []byte(`"name":"pay"`), 1)
		inv.Mode = clikit.Help
		var out, diagnostics bytes.Buffer
		code := Execute(t.Context(), inv, []string{"status"}, &out, &diagnostics)
		prefix := "kubebao --target prod cluster"
		if entry == "kubectl" {
			prefix = "kubectl " + prefix
		}
		if code != 0 || !strings.Contains(out.String(), prefix+" status pay -n context-namespace --kubeconfig FILE") ||
			!strings.Contains(out.String(), "--kubeconfig FILE | jq") || strings.Contains(out.String(), "--target pay") {
			t.Fatalf("hosted examples: exit %d %s %s", code, &out, &diagnostics)
		}
		out.Reset()
		inv.Mode = clikit.Complete
		args := []string{"check", "--kubeconfig", "/missing/config", "--wait", "--poll-interval", "1s", "--require", ""}
		if code := Execute(
			t.Context(),
			inv,
			args,
			&out,
			&diagnostics,
		); code != 0 ||
			out.String() != "available\nlatest-backup-tested\n:4\n" {
			t.Fatalf("hosted completion: exit %d %s %s", code, &out, &diagnostics)
		}
	}
}

func TestInvalidPrefixCannotBecomeValidOnSecondParse(t *testing.T) {
	t.Parallel()
	root := &cobra.Command{Use: "cluster"}
	var watch bool
	root.Flags().BoolVar(&watch, "watch", false, "")
	value := &once{cmd: root, Value: root.Flags().Lookup("watch").Value}
	if value.Set("bad") == nil || value.seen || value.Set("bad") == nil || value.Set("true") != nil || !watch || value.Set("true") == nil {
		t.Error("an invalid parse counted as a supplied boolean, or a duplicate was accepted")
	}
	var out, diagnostics bytes.Buffer
	code := direct(t.Context(), []string{"status", "prod", "--color", "PRIVATE_CANARY"}, &out, &diagnostics)
	if code != 1 || out.Len() != 0 || strings.Contains(diagnostics.String(), "PRIVATE_CANARY") {
		t.Fatalf("invalid color: exit %d, %s", code, &diagnostics)
	}
}

func TestRepeatedHelpCannotWriteOrRead(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	config := statusConfig(t, server.URL)
	for _, help := range [][]string{{"-h", "--help=false"}, {"--help=false", "-h"}} {
		file := filepath.Join(t.TempDir(), "output")
		for _, command := range [][]string{
			{"support-bundle", "--output-file", file},
			{"pause", "--submit", "--request-file", file},
			{"observe", "--request-file", file},
		} {
			command = append(command, "--kubeconfig", config)
			var out, diag bytes.Buffer
			code := Execute(t.Context(), targetInvocation("kubebao", "kubebao.org"), append(command, help...), &out, &diag)
			if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "repeated value for --help") {
				t.Errorf("%s %v: exit %d, %s", command[0], help, code, &diag)
			}
		}
		if _, err := os.Lstat(file); !os.IsNotExist(err) || requests.Load() != 0 {
			t.Errorf("%v reached a file or HTTP", help)
		}
	}
}

func TestReportWriteFailureWinsOverResult(t *testing.T) {
	t.Parallel()
	server := statusServer(t, "context-namespace", func(w http.ResponseWriter, _ *http.Request) {
		writeStatusFixture(w, "context-namespace", "cluster")
	})
	cfg := statusConfig(t, server.URL)
	for _, format := range []string{"text", "json"} {
		for _, args := range [][]string{{"status", "prod"}, {"check", "prod", "--require", "available"}} {
			args = append(args, "--kubeconfig", cfg, "--api-group", "openbao.org", "-o", format)
			var diagnostics bytes.Buffer
			if code := direct(
				t.Context(),
				args,
				failingWriter{},
				&diagnostics,
			); code != 1 ||
				!strings.Contains(diagnostics.String(), "output unavailable") {
				t.Fatalf("%v: exit %d %s", args, code, &diagnostics)
			}
		}
		for _, denied := range []bool{false, true} {
			list := listServer(t, denied)
			args := []string{"list", "--kubeconfig", statusConfig(t, list.URL), "-o", format}
			var diagnostics bytes.Buffer
			if code := direct(
				t.Context(),
				args,
				failingWriter{},
				&diagnostics,
			); code != 1 ||
				!strings.Contains(diagnostics.String(), "output unavailable") {
				t.Fatalf("list denied=%v: exit %d %s", denied, code, &diagnostics)
			}
		}
	}
}
