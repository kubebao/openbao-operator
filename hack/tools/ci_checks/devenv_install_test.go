package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The advisory job must install devenv only from the revision that the root of devenv.lock pins. The test runs
// the workflow step with a nix that records its arguments.
func TestDevenvInstallsFromLockedNixpkgs(t *testing.T) {
	t.Parallel()
	const (
		root   = "../../../"
		rev    = "0123456789abcdef0123456789abcdef01234567"
		want   = "profile add github:NixOS/nixpkgs/" + rev + "?narHash=sha256-%2B%2F" + "%s%3D#devenv\n"
		yaml   = "inputs:\n  nixpkgs:\n    url: github:NixOS/nixpkgs/nixos-unstable\n"
		source = "the nixpkgs source is not github:NixOS/nixpkgs"
		short  = "the nixpkgs revision is not a full commit"
	)
	hash := strings.Repeat("a", 41)
	var step string
	for _, s := range readChannelWorkflow(t, root+ciWorkflow).Jobs["devenv-contract"].Steps {
		if strings.HasPrefix(s.Name, "Install devenv") {
			step = s.Run
		}
	}
	if step == "" {
		t.Fatal("the devenv job has no install step")
	}
	pin := func() map[string]any {
		return map[string]any{
			"locked": map[string]any{"type": "github", "owner": "NixOS", "repo": "nixpkgs", "rev": rev,
				"narHash": "sha256-+/" + hash + "="},
			"original": map[string]any{"type": "github", "owner": "NixOS", "repo": "nixpkgs", "ref": "nixos-unstable"},
		}
	}
	// lock names the input nixpkgs_2, as Nix does when another input also has a nixpkgs.
	lock := func(change func(inputs, locked, original map[string]any)) string {
		node, inputs := pin(), map[string]any{"nixpkgs": "nixpkgs_2"}
		change(inputs, node["locked"].(map[string]any), node["original"].(map[string]any))
		decoy := pin()
		decoy["locked"].(map[string]any)["rev"] = strings.Repeat("f", 40)
		data, err := json.Marshal(map[string]any{"version": 7, "root": "root", "nodes": map[string]any{
			"root": map[string]any{"inputs": inputs}, "nixpkgs": decoy, "nixpkgs_2": node}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	locked := func(key string, value any) string {
		return lock(func(_, locked, _ map[string]any) { locked[key] = value })
	}
	valid := lock(func(_, _, _ map[string]any) {})
	for _, test := range []struct{ name, lock, yaml, problem string }{
		{"valid", valid, yaml, ""},
		{"other branch, same revision", lock(func(_, _, original map[string]any) { original["ref"] = "nixos-26.11" }),
			strings.Replace(yaml, "nixos-unstable", "nixos-26.11", 1), ""},
		{"no lock", "", yaml, "Could not open file"},
		{"malformed lock", valid[1:], yaml, "parse error"},
		{"two documents", valid + valid, yaml, "expected one JSON document"},
		{"no root input", lock(func(inputs, _, _ map[string]any) { delete(inputs, "nixpkgs") }), yaml,
			"no nixpkgs input of its own"},
		{"followed input", lock(func(inputs, _, _ map[string]any) { inputs["nixpkgs"] = []string{"devenv", "nixpkgs"} }),
			yaml, "no nixpkgs input of its own"},
		{"missing node", lock(func(inputs, _, _ map[string]any) { inputs["nixpkgs"] = "nixpkgs_3" }), yaml, source},
		{"other owner", locked("owner", "someone"), yaml, source},
		{"other repository", locked("repo", "devenv-nixpkgs"), yaml, source},
		{"other source type", locked("type", "tarball"), yaml, source},
		{"other GitHub host", locked("host", "github.example"), yaml, source},
		{"no revision", locked("rev", nil), yaml, "cannot be matched"},
		{"short revision", locked("rev", rev[:12]), yaml, short},
		{"branch as revision", locked("rev", "nixos-unstable"), yaml, short},
		{"revision with a second line", locked("rev", rev+"\n"), yaml, short},
		{"no content hash", locked("narHash", nil), yaml, "cannot be matched"},
		{"malformed content hash", locked("narHash", "sha256-"+hash), yaml, "the nixpkgs hash is malformed"},
		{"stale lock", valid, strings.Replace(yaml, "nixos-unstable", "nixos-26.11", 1), "devenv.yaml requests"},
		{"no declared input", valid, "inputs: {}\n", "devenv.yaml requests"},
	} {
		dir := t.TempDir()
		for _, path := range []string{"hack/dev/verify-devenv.sh", "hack/dev/tool-versions.env"} {
			data, err := os.ReadFile(root + path)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, path), string(data))
		}
		if test.lock != "" {
			writeFile(t, filepath.Join(dir, "devenv.lock"), test.lock)
		}
		writeFile(t, filepath.Join(dir, "devenv.yaml"), test.yaml)
		calls := filepath.Join(dir, "calls")
		for name, body := range map[string]string{
			"nix": `printf '%s\n' "$*" >> "` + calls + `"`, "devenv": "echo devenv 2.2.1",
		} {
			path := filepath.Join(dir, "bin", name)
			writeFile(t, path, "#!/bin/sh\n"+body+"\n")
			if err := os.Chmod(path, 0755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-ec", step)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
			"GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary.md"))
		log, err := cmd.CombinedOutput()
		installed, _ := os.ReadFile(calls)
		if test.problem == "" {
			if expected := strings.Replace(want, "%s", hash, 1); err != nil || string(installed) != expected {
				t.Errorf("%s: installed %q, want %q: %v\n%s", test.name, installed, expected, err, log)
			}
		} else if err == nil || len(installed) != 0 || !strings.Contains(string(log), test.problem) {
			t.Errorf("%s: installed %q, want only the problem %q: %v\n%s", test.name, installed, test.problem, err, log)
		}
	}
}
