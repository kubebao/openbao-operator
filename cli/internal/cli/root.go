// Package cli provides the standalone and hosted Cluster command tree.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubebao/openbao-operator-cli/clikit"
	"github.com/kubebao/openbao-operator-cli/clikit/command"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	local "github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
)

// Execute receives an invocation already decoded by the Kit. Build a fresh tree
// so parsed flags and the selected identity cannot carry over to another call.
func Execute(ctx context.Context, inv clikit.Invocation, args []string, out, stderr io.Writer) int {
	binding, err := selectedBinding(inv.Target)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	term := &terminal{
		entry: inv.Entry, binding: binding, color: inv.Display.Color,
		environ: os.Environ(), diagnostics: stderr, args: args,
	}
	root := newClusterCommand(buildinfo.Current(), term)
	term.addFlags(root)
	root.SetOut(out)
	var diagnostic strings.Builder
	root.SetErr(&diagnostic)
	root.SetFlagErrorFunc(flagError)
	prefix := strings.Join(render.Invocation(inv.Entry, term.targetName()), " ")
	term.prepare(root, prefix)
	code := command.Execute(ctx, root, inv, args)
	if diagnostic.Len() > 0 {
		_, _ = io.WriteString(stderr, diagnostic.String())
		return code
	}
	if term.result.code != 0 {
		term.writeError(stderr, term.result)
		return term.result.code
	}
	return code
}

func newClusterCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	root := &cobra.Command{
		Use: "kubebao-cluster", Short: "Inspect and manage OpenBao clusters",
		Long: "Read OpenBaoCluster status, verify a requirement, or diagnose a live cluster or support bundle.\n" +
			"Use --dry-run or --submit with a new request file for pause, resume, maintenance and restart.\n" +
			"Observe checks a saved request without making changes.",
		Example: "  kubebao cluster status prod -n security\n" +
			"  kubebao cluster check prod -n security --require available",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.AddCommand(newListCommand(info, term), newStatusCommand(info, term), newClusterCheck(info, term),
		newDoctorCommand(info, term), newBundleCommand(info, term), newObserveCommand(info, term),
		newPauseCommand(info, term, true), newPauseCommand(info, term, false),
		newMaintenanceCommand(info, term), newRestartCommand(info, term))
	return root
}

type binding struct {
	Target, Context, Namespace, Name, APIGroup string
}

// The Kit rejects duplicate keys, invalid versions and implicit targets.
// Decode exact, case-sensitive project fields without accepting case aliases.
func selectedBinding(target *clikit.Target) (*binding, error) {
	if target == nil {
		return nil, nil
	}
	var fields map[string]string
	if json.Unmarshal(target.Binding, &fields) != nil || len(fields) != 4 ||
		len(validation.IsDNS1123Label(fields["namespace"])) != 0 || len(validation.IsDNS1123Subdomain(fields["name"])) != 0 ||
		fields["apiGroup"] != "kubebao.org" && fields["apiGroup"] != "openbao.org" {
		return nil, errors.New("a Cluster target requires context, namespace, name and apiGroup (kubebao.org or openbao.org)")
	}
	contextName := fields["context"]
	if contextName == "" || len(contextName) > 512 || strings.TrimSpace(contextName) != contextName ||
		local.Clean(contextName) != contextName ||
		strings.ContainsFunc(contextName, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return nil, errors.New("invalid Cluster target context")
	}
	return &binding{
		Target: target.Name, Context: contextName, Namespace: fields["namespace"],
		Name: fields["name"], APIGroup: fields["apiGroup"],
	}, nil
}

// Cobra reports raw flag arguments by default. Keep local inventory and
// kubeconfig paths out of validation failures.
func flagError(_ *cobra.Command, err error) error {
	if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
		if invalid.GetFlag().Value.Type() != "string" {
			return fmt.Errorf("invalid or repeated value for --%s", invalid.GetFlag().Name)
		}
		return fmt.Errorf("--%s: %w", invalid.GetFlag().Name, invalid.Unwrap())
	}
	return err
}

// String flags use the Kit. Keep pflag's native duration and boolean
// parsing, including short forms, but reject repeated selections.
type once struct {
	pflag.Value
	cmd        *cobra.Command
	first      string
	seen       bool
	beforeName bool
}

func (v *once) Set(value string) error {
	if v.seen {
		// Cobra reparses the completed prefix. A literal argument with the
		// reserved name must not enable duplicates in an ordinary command.
		for _, child := range v.cmd.Root().Commands() {
			if child.Name() == cobra.ShellCompRequestCmd && child.CalledAs() != "" && value == v.first {
				return nil
			}
		}
		return errors.New("specify this flag only once")
	}
	if err := v.Value.Set(value); err != nil {
		return err
	}
	v.seen, v.first = true, value
	v.beforeName = v.cmd.Flags().NArg() == 0
	return nil
}

func (t *terminal) prepare(cmd *cobra.Command, prefix string) {
	wrap := func(f *pflag.Flag) {
		if f.Value.Type() != "string" || f.Name == "color" {
			f.Value = &once{Value: f.Value, cmd: cmd}
		}
	}
	cmd.InitDefaultHelpFlag()
	cmd.LocalFlags().VisitAll(wrap)
	if t.binding == nil && cmd.Name() != "doctor" && (t.entry == "" || cmd.LocalFlags().Lookup("submit") == nil) {
		cmd.Use = strings.Replace(cmd.Use, "[NAME]", "NAME", 1)
	}
	if cmd.Example != "" {
		var lines []string
		for line := range strings.SplitSeq(cmd.Example, "\n") {
			if t.binding != nil && (cmd.Name() == "list" || strings.Contains(line, "--bundle")) {
				continue
			}
			if b := t.binding; b != nil {
				line = strings.NewReplacer("-n security", "-n "+b.Namespace, " prod ", " "+b.Name+" ").Replace(line)
			}
			line = strings.Replace(line, "kubebao cluster", prefix, 1)
			if t.entry != "" && !strings.Contains(line, "--bundle") {
				before, after, piped := strings.Cut(line, " | ")
				line = before + " --kubeconfig FILE"
				if piped {
					line += " | " + after
				}
			}
			lines = append(lines, line)
		}
		cmd.Example = strings.Join(lines, "\n")
	}
	for _, child := range cmd.Commands() {
		t.prepare(child, prefix)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
