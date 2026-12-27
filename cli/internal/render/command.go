package render

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// Invocation returns the entry point words without interpreting any shell input.
func Invocation(entry, target string) []string {
	if entry == "" {
		return []string{"kubebao-cluster"}
	}
	var words []string
	if entry == "kubectl" {
		words = append(words, "kubectl")
	}
	words = append(words, "kubebao")
	if target != "" {
		words = append(words, "--target", target)
	}
	return append(words, "cluster")
}

// LocalCommand pins the exact selection without exposing a local credential
// file. FILE stands for the same trusted kubeconfig used for this invocation.
func LocalCommand(target evidence.Target, executable string, args ...string) string {
	s := target.Selection
	if s == nil || s.Context == "" || s.Merged {
		return ""
	}
	parts := []string{executable}
	if executable == "kubebao-cluster" {
		parts = Invocation(s.Entry, s.Target)
	}
	parts = append(parts, args...)
	return commandLine(append(parts, "--context", s.Context, "--kubeconfig", "FILE"))
}

func commandLine(parts []string) string {
	for i, value := range parts {
		if !commandValue(value) {
			return ""
		}
		parts[i] = shellQuote(value)
	}
	return strings.Join(parts, " ")
}

// FileCommand renders an offline invocation without a target.
func FileCommand(entry string, args ...string) string {
	return commandLine(append(Invocation(entry, ""), args...))
}

// ClusterCommand keeps the selected namespace and API group.
func ClusterCommand(target evidence.Target, verb string, args ...string) string {
	if verb == "list" && target.Selection != nil && target.Selection.Target != "" {
		return ""
	}
	parts := append([]string{verb}, args...)
	if target.Namespace != "" {
		parts = append(parts, "-n", target.Namespace)
	}
	if target.APIGroup != "" {
		parts = append(parts, "--api-group", target.APIGroup)
	}
	return LocalCommand(target, "kubebao-cluster", parts...)
}

func commandValue(value string) bool {
	return utf8.ValidString(value) && evidence.Clean(value) == value && !strings.ContainsFunc(value, unicode.IsControl)
}

func shellQuote(value string) string {
	if value != "" && !strings.ContainsFunc(value, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("_./:=@%+,-", r)
	}) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// ListAccessHint keeps a denied namespace read distinct from an empty list.
func ListAccessHint(steps []evidence.Step, all bool) string {
	for _, step := range steps {
		if step.Action == "list" && step.Outcome == "denied" {
			if all {
				return "  Select an authorized namespace with -n NAME instead of -A.\n"
			}
			return "  Check the namespace with -n NAME or ask the administrator for list access.\n"
		}
	}
	return ""
}
