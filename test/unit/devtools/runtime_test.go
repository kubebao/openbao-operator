package devtools_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func bashPath(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func sourceScript(t *testing.T, name, root string) string {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", "..", name))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	write(t, path, string(contents), 0755)
	return path
}

func TestAPIReferencePublication(t *testing.T) {
	for _, name := range []string{"missing perl", "failed perl", "success"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			script := sourceScript(t, "hack/docs/generate-api-reference.sh", root)
			published := filepath.Join(root, "website/generated/api-reference.md")
			write(t, published, "previous reference\n", 0644)
			tool := filepath.Join(root, "crd-ref-docs")
			write(t, tool, "#!"+bashPath(t)+`
for argument in "$@"; do
 case "$argument" in --output-path=*) output="${argument#*=}" ;; esac
done
cat > "$output" <<'RAW'
# API Reference
## Packages
### Resource Types
- [OpenBaoCluster](#openbaocluster)

#### OpenBaoCluster
<Example>
RAW
`, 0755)
			env := append(os.Environ(), "CRD_REF_DOCS_BIN="+tool)
			switch name {
			case "missing perl":
				bin := filepath.Join(root, "minimal-bin")
				dirname, err := exec.LookPath("dirname")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(bin, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dirname, filepath.Join(bin, "dirname")); err != nil {
					t.Fatal(err)
				}
				env = append(env, "PATH="+bin)
			case "failed perl":
				bin := filepath.Join(root, "failure-bin")
				write(t, filepath.Join(bin, "perl"), "#!"+bashPath(t)+"\nexit 23\n", 0755)
				env = append(env, "PATH="+bin+":"+os.Getenv("PATH"))
			}
			cmd := exec.Command(bashPath(t), script)
			cmd.Env = env
			log, err := cmd.CombinedOutput()
			got, readErr := os.ReadFile(published)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if name == "success" {
				if err != nil {
					t.Fatalf("generate: %v\n%s", err, log)
				}
				if !strings.Contains(string(got), "&lt;Example&gt;") {
					t.Fatalf("missing escaped generated content: %s", got)
				}
			} else {
				if err == nil {
					t.Fatalf("generator accepted %s", name)
				}
				if string(got) != "previous reference\n" {
					t.Fatalf("failure replaced previous reference: %s", got)
				}
				if name == "missing perl" && !strings.Contains(string(log), "perl is required") {
					t.Fatalf("missing prerequisite diagnostic: %s", log)
				}
			}
			leftovers, err := filepath.Glob(published + ".tmp.*")
			if err != nil || len(leftovers) > 0 {
				t.Fatalf("temporary output retained: %v, %v", leftovers, err)
			}
		})
	}
}
