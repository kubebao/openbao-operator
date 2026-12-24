package main

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// checkoutEdit replaces the first occurrence of old with text. Without old it
// appends text, and without either it deletes the file.
type checkoutEdit struct{ path, old, text string }

// Run the actual Make target with the vendored Ginkgo CLI and an editable copy of the E2E sources.
func TestVerifyE2EManifestIsReadOnlyAndUsesFreshCatalog(t *testing.T) {
	t.Parallel()
	const (
		outdated  = "The E2E catalog is out of date. Run 'make e2e-catalog'"
		suites    = "test/e2e/suites.yaml"
		specs     = "test/e2e/restore_minimal_test.go"
		addedFile = "test/e2e/added_test.go"
		addedSpec = "package e2e\nimport . \"github.com/onsi/ginkgo/v2\"\n" +
			"var _ = It(\"is added\", Label(\"case:added\"), func() {})\n"
	)
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	ginkgo := filepath.Join(t.TempDir(), "ginkgo")
	build := exec.Command("go", "build", "-mod=vendor", "-o", ginkgo, "github.com/onsi/ginkgo/v2/ginkgo")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Ginkgo: %v\n%s", err, output)
	}
	for _, test := range []struct {
		name  string
		edits []checkoutEdit
		want  string // Empty when verification must pass.
	}{
		{"valid local edit", []checkoutEdit{{suites, "", "# local note\n"}}, ""},
		{"changed output", []checkoutEdit{{"test/e2e/catalog/README.md", "", "stale\n"}}, outdated},
		{"extra output", []checkoutEdit{{"test/e2e/catalog/suites/Old_test.md", "", "old\n"}}, outdated},
		{"missing output", []checkoutEdit{{"test/e2e/catalog/suites/restore_minimal_test.md", "", ""}}, outdated},
		// The validators reject this catalog, so reaching the comparison proves they read the fresh one.
		{"invalid committed cases", []checkoutEdit{{"test/e2e/catalog/cases.json", "[", "{"}}, outdated},
		{"invalid spec", []checkoutEdit{{addedFile, "", "package"}}, addedFile},
		{"unregistered spec", []checkoutEdit{{addedFile, "", addedSpec}}, addedFile},
		{"duplicate case ID", []checkoutEdit{
			{specs, "case:restore-minimal-scheduled", "case:restore-minimal-static"},
		}, "requires a unique stable case ID"},
		{"missing case ID", []checkoutEdit{{specs, "case:restore-minimal-static", "smoke"}}, "explicit case"},
		{"invalid lane filter", []checkoutEdit{{suites, `labelFilter: "`, `labelFilter: "((`}}, "labelFilter"},
		{"lane filter drops a scenario", []checkoutEdit{
			{suites, `"(case:controller-jwt-renewal-recovery`, `"(case:no-such-scenario`},
		}, "absent from all full lane selectors"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := editableCheckout(t, root, test.edits)
			before := snapshot(t, filepath.Join(dir, "test/e2e"))
			output, err := runMake(t, dir, "-o", "ginkgo", "verify-e2e-manifest", "GINKGO="+ginkgo)
			if (err == nil) != (test.want == "") || !strings.Contains(output, test.want) {
				t.Errorf("verification = %v, want output containing %q:\n%s", err, test.want, output)
			}
			if !maps.Equal(before, snapshot(t, filepath.Join(dir, "test/e2e"))) {
				t.Error("verification changed the checkout")
			}
		})
	}
	for name, script := range map[string]string{"failed": "exit 1", "empty": "exit 0"} {
		t.Run(name+" temporary directory", func(t *testing.T) {
			t.Parallel()
			dir, bin := editableCheckout(t, root, nil), t.TempDir()
			before := snapshot(t, filepath.Join(dir, "test/e2e"))
			if err := os.WriteFile(filepath.Join(bin, "mktemp"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			path := "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")
			output, err := runMake(t, dir, "-o", "ginkgo", "verify-e2e-manifest", "GINKGO="+ginkgo, path)
			if err == nil || strings.Contains(output, outdated) {
				t.Errorf("verification continued without a temporary directory: %v\n%s", err, output)
			}
			if !maps.Equal(before, snapshot(t, filepath.Join(dir, "test/e2e"))) {
				t.Error("verification changed the checkout")
			}
		})
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Parallel()
			dir, bin := editableCheckout(t, root, nil), t.TempDir()
			before := snapshot(t, filepath.Join(dir, "test/e2e"))
			// Pause at the first validator, when the temporary catalog is complete.
			ready := filepath.Join(bin, "ready")
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *hack/tools/e2e_manifest*) : > '%s'; exec sleep 60 ;; esac\n"+
				"exec '%s' \"$@\"\n", ready, realGo)
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd, checkTemp := makeCommand(t, dir, "-o", "ginkgo", "verify-e2e-manifest", "GINKGO="+ginkgo,
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(ready); err == nil {
					break
				}
			}
			if err := syscall.Kill(-cmd.Process.Pid, signal); err != nil {
				t.Error(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Error("interrupted verification passed")
			}
			if _, err := os.Stat(ready); err != nil {
				t.Errorf("verification did not reach the validators: %v", err)
			}
			checkTemp()
			if !maps.Equal(before, snapshot(t, filepath.Join(dir, "test/e2e"))) {
				t.Error("verification changed the checkout")
			}
		})
	}
	for _, target := range []string{
		"e2e-manifest-validate", "e2e-ci-matrix-validate", "e2e-nightly-matrix-validate", "e2e-release-matrix-validate",
	} {
		t.Run(target+" reads the selected catalog", func(t *testing.T) {
			t.Parallel()
			dir := editableCheckout(t, root, []checkoutEdit{{"empty.json", "", "[]\n"}})
			if output, err := runMake(t, dir, target); err != nil {
				t.Errorf("committed catalog rejected: %v\n%s", err, output)
			}
			if output, err := runMake(t, dir, target, "E2E_CATALOG=empty.json"); err == nil {
				t.Errorf("selected catalog ignored:\n%s", output)
			}
		})
	}
}

func editableCheckout(t *testing.T, root string, edits []checkoutEdit) string {
	t.Helper()
	dir := t.TempDir()
	for _, path := range []string{"Makefile", "mk", "go.mod", "go.sum", "vendor", "hack", "internal", "api"} {
		if err := os.Symlink(filepath.Join(root, path), filepath.Join(dir, path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CopyFS(filepath.Join(dir, "test/e2e"), os.DirFS(filepath.Join(root, "test/e2e"))); err != nil {
		t.Fatal(err)
	}
	for _, edit := range edits {
		path := filepath.Join(dir, edit.path)
		if edit.old == "" && edit.text == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil && (edit.old != "" || !os.IsNotExist(err)) {
			t.Fatal(err)
		}
		content := string(data) + edit.text
		if edit.old != "" {
			before, after, found := strings.Cut(string(data), edit.old)
			if !found {
				t.Fatalf("%s does not contain %q", edit.path, edit.old)
			}
			content = before + edit.text + after
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runMake(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd, checkTemp := makeCommand(t, dir, args...)
	output, err := cmd.CombinedOutput()
	checkTemp()
	return string(output), err
}

// makeCommand returns a Make command and a check that it left TMPDIR as it was, including the files of
// other programs.
func makeCommand(t *testing.T, dir string, args ...string) (*exec.Cmd, func()) {
	t.Helper()
	temp := filepath.Join(t.TempDir(), "with spaces")
	if err := os.MkdirAll(filepath.Join(temp, "catalog"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "catalog", "cases.json"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "test/e2e/catalog"), filepath.Join(temp, "link")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, temp)
	cmd := exec.Command("make", append([]string{"--no-print-directory"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TMPDIR="+temp)
	return cmd, func() {
		t.Helper()
		if after := snapshot(t, temp); !maps.Equal(before, after) {
			t.Errorf("temporary files changed from %v to %v", before, after)
		}
	}
}

// Modification times also catch files rewritten with the same content.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files[path] = fmt.Sprint(info.Mode(), info.ModTime(), info.Size())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
