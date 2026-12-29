package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"
)

// terminal holds presentation settings shared by every command.
type terminal struct {
	entry       string
	binding     *binding
	diagnostics io.Writer
	result      commandResult
	color       string
	args        []string
	environ     []string
}

func (t *terminal) mode() ui.ColorMode {
	mode := ui.ColorMode(t.color)
	if !mode.Valid() {
		return ui.ColorAuto
	}
	return mode
}

func (t *terminal) stdout(command *cobra.Command) *ui.Output {
	return ui.NewOutput(command.OutOrStdout(), t.mode(), t.environ)
}

func (t *terminal) stderr() *ui.Output {
	return ui.NewOutput(t.diagnostics, t.mode(), t.environ)
}

func (t *terminal) addFlags(root *cobra.Command) {
	if t.entry == "" {
		root.PersistentFlags().StringVar(&t.color, "color", string(ui.ColorAuto),
			"Use colour in text output: auto, always, or never; auto honours NO_COLOR")
		_ = root.RegisterFlagCompletionFunc("color", cobra.FixedCompletions([]cobra.Completion{"auto", "always", "never"},
			cobra.ShellCompDirectiveNoFileComp))
	}
	root.PersistentPreRunE = func(command *cobra.Command, _ []string) error {
		if !ui.ColorMode(t.color).Valid() {
			return errors.New("unsupported color mode: use auto, always, or never")
		}
		if output, _ := command.Flags().GetString("output"); output == "json" {
			t.color = string(ui.ColorNever)
		}
		return nil
	}
}

// writeError reports a failure on standard error. Results that already produced a report
// (findings, incomplete evidence) get a short note instead of an error banner.
func (t *terminal) writeError(stderr io.Writer, err error) {
	output := ui.NewOutput(stderr, t.mode(), t.environ)
	var result interface{ ExitCode() int }
	if errors.As(err, &result) && result.ExitCode() > 1 {
		_, _ = fmt.Fprintln(output, ui.Faint("kubebao: "+err.Error()))
		return
	}
	_, _ = fmt.Fprintln(output, ui.Paint(ui.Bad, "Error:")+" "+err.Error())
}

// delivered preserves a nonzero result only after the report was written.
// A failed write always returns an execution error, even for an unmet check.
func (t *terminal) delivered(err error) error {
	if r, ok := errors.AsType[commandResult](err); ok {
		t.result = r
		return nil
	}
	return err
}

func (t *terminal) targetName() string {
	if t.binding != nil {
		return t.binding.Target
	}
	return ""
}
