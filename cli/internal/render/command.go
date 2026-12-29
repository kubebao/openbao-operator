// Package render formats Cluster observations and suggests follow-up commands.
package render

import (
	"github.com/kubebao/openbao-operator-cli/clikit/commandline"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// LocalCommand pins the exact selection without exposing a local credential
// file. FILE stands for the same trusted kubeconfig used for this invocation.
func LocalCommand(target evidence.Target, executable string, args ...string) string {
	s := target.Selection
	if s == nil || s.Context == "" || s.Merged {
		return ""
	}
	parts := []string{executable}
	if executable == "kubebao-cluster" {
		parts = commandline.Prefix(s.Entry, "cluster", s.Target)
	}
	parts = append(parts, args...)
	return commandline.Join(append(parts, "--context", s.Context, "--kubeconfig", "FILE"))
}

// FileCommand renders an offline invocation without a target.
func FileCommand(entry string, args ...string) string {
	return commandline.Join(append(commandline.Prefix(entry, "cluster", ""), args...))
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
