package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// generated starts the message that the catalog generator prints.
const generated = "Wrote "

// checkoutEdit replaces the first occurrence of old with text. Without old it
// appends text, and without either it deletes the file.
type checkoutEdit struct{ path, old, text string }

// Run the actual Make target with an editable copy of the E2E sources.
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
	root, verify := verifyCommand(t)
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
			output, err := runMake(t, dir, verify...)
			if (err == nil) != (test.want == "") || !strings.Contains(output, test.want) {
				t.Errorf("verification = %v, want output containing %q:\n%s", err, test.want, output)
			}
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

func TestVerifyE2EManifestRunsAndCleansUp(t *testing.T) {
	t.Parallel()
	root, verify := verifyCommand(t)
	for flags, want := range map[string]int{"--dry-run": 0, "-knj4": 0, "--question": 1, "-qj4": 1, "--touch": 0} {
		t.Run("without running "+flags, func(t *testing.T) {
			t.Parallel()
			// A run that executes the recipe fails with status 2, because the catalog is out of date.
			dir := editableCheckout(t, root, []checkoutEdit{{"test/e2e/catalog/README.md", "", "stale\n"}})
			cmd, checkTemp := makeCommand(t, dir, append(slices.Clone(verify), flags)...)
			output, _ := cmd.CombinedOutput()
			checkTemp()
			if cmd.ProcessState.ExitCode() != want || strings.Contains(string(output), generated) {
				t.Errorf("status = %d, want %d:\n%s", cmd.ProcessState.ExitCode(), want, output)
			}
		})
	}
	t.Run("parallel run", func(t *testing.T) {
		t.Parallel()
		args := append(slices.Clone(verify), "-j2")
		// Only pipes depend on the recipe prefix. They are the default before Make 4.4.
		if help, err := exec.Command("make", "--help").Output(); err != nil {
			t.Fatal(err)
		} else if strings.Contains(string(help), "--jobserver-style") {
			args = append(args, "--jobserver-style=pipe")
		}
		output, err := runMake(t, editableCheckout(t, root, nil), args...)
		if err != nil || !strings.Contains(output, generated) || strings.Contains(output, "jobserver unavailable") {
			t.Errorf("the nested Make does not share the job slots: %v\n%s", err, output)
		}
	})
	realTemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Fatal(err)
	}
	create := fmt.Sprintf("dir=$('%s' -d) || exit 1; ", realTemp)
	for _, test := range []struct{ name, script string }{
		{"failed", "exit 1"},
		{"empty", "exit 0"},
		{"failed with an existing path", `echo "$TMPDIR"; exit 1`},
		// Signal the whole process group, as a terminal does, before the recipe knows the new directory.
		{"interrupt while creating", create + `kill -s INT 0; echo "$dir"`},
		{"terminated while creating", create + `kill -s TERM 0; echo "$dir"`},
	} {
		t.Run(test.name+" temporary directory", func(t *testing.T) {
			t.Parallel()
			dir := editableCheckout(t, root, nil)
			before := snapshot(t, filepath.Join(dir, "test/e2e"))
			output, err := runMake(t, dir, append(slices.Clone(verify), stubCommand(t, "mktemp", test.script))...)
			if err == nil || strings.Contains(output, generated) {
				t.Errorf("verification continued: %v\n%s", err, output)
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
			dir, ready := editableCheckout(t, root, nil), filepath.Join(t.TempDir(), "ready")
			before := snapshot(t, filepath.Join(dir, "test/e2e"))
			// Pause at the first validator, when the temporary catalog is complete.
			script := fmt.Sprintf(`case "$*" in *hack/tools/e2e_manifest*) : > '%s'; exec sleep 60 ;; esac; exec '%s' "$@"`,
				ready, realGo)
			cmd, checkTemp := makeCommand(t, dir, append(slices.Clone(verify), stubCommand(t, "go", script))...)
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
}

// verifyCommand returns the repository and the Make arguments that verify the catalog with the vendored Ginkgo CLI.
func verifyCommand(t *testing.T) (string, []string) {
	t.Helper()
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
	return root, []string{"-o", "ginkgo", "verify-e2e-manifest", "GINKGO=" + ginkgo}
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

// stubCommand writes a shell script that replaces a command, and returns the PATH setting that selects it.
func stubCommand(t *testing.T, name, script string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")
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
	// Ignore the flags of the Make process that runs this test. Without trimmed paths, the Go cache keeps
	// new executables for every copied checkout.
	cmd.Env = append(os.Environ(), "TMPDIR="+temp, "MAKEFLAGS=", "GOFLAGS_VENDOR=-mod=vendor -trimpath")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, func() {
		t.Helper()
		if after := snapshot(t, temp); !maps.Equal(before, after) {
			t.Errorf("temporary files changed from %v to %v", before, after)
		}
	}
}

func TestSnapshotDetectsHiddenChanges(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "outside")
	file, link := filepath.Join(dir, "file"), filepath.Join(dir, "link")
	modified := time.Now().Add(-time.Hour)
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	write(file, "old")
	write(outside, "old")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	if !strings.HasSuffix(before[link], " "+outside) {
		t.Errorf("link target not recorded: %q", before[link])
	}
	write(outside, "changed")
	if !maps.Equal(before, snapshot(t, dir)) {
		t.Error("snapshot followed a link")
	}
	write(file, "new")
	if after := snapshot(t, dir); before[file] == after[file] {
		t.Errorf("edit with the same size and time not detected: %q", after[file])
	}
}

// snapshot records the metadata of every entry, the content of regular files and the target of links, without
// following links. Modification times also catch files rewritten with the same content.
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
		var content string
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = fmt.Sprintf("%x", sha256.Sum256(data))
		case info.Mode()&fs.ModeSymlink != 0:
			if content, err = os.Readlink(path); err != nil {
				return err
			}
		}
		files[path] = fmt.Sprintf("%v %v %d %s", info.Mode(), info.ModTime(), info.Size(), content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
