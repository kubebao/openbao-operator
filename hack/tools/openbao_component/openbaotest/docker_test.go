package openbaotest

import (
	"os/exec"
	"testing"
)

func TestDockerExit(t *testing.T) {
	for _, tc := range []struct{ stderr, want string }{
		{"password=secret\n::warning::sensitive", "unknown"},
		{"Error response from daemon: pull access denied for private/image", "pull access denied"},
		{"dial unix /private/socket: permission denied", "permission denied"},
	} {
		_, err := exec.Command("sh", "-c", `echo "$1" >&2; exit 125`, "sh", tc.stderr).Output()
		if code, got := diagnostic(t.Context(), err); code != 125 || got != tc.want {
			t.Errorf("got %d %q, want 125 %q", code, got, tc.want)
		}
	}
}
