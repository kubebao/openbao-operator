package cli

import (
	"context"
	"errors"
	"time"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"
	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"
)

const (
	defaultPollInterval = 2 * time.Second
	minPollInterval     = 100 * time.Millisecond
	defaultWaitTimeout  = 2 * time.Minute
)

type displayOptions struct {
	output  string
	verbose bool
}

func (d *displayOptions) addFlags(command *cobra.Command) {
	kit.OutputFlag(command, &d.output)
	command.Flags().BoolVarP(&d.verbose, "verbose", "v", false, "Include identities, evidence fields, and interpretation limits")
}

type watchOptions struct {
	watch    bool
	interval time.Duration
}

func (w *watchOptions) addFlags(command *cobra.Command) {
	command.Flags().
		BoolVarP(&w.watch, "watch", "w", false, "Refresh the same UID until interrupted or collection fails. JSON uses one line per sample")
	addPollInterval(command, &w.interval)
}

func addPollInterval(command *cobra.Command, interval *time.Duration) {
	command.Flags().DurationVar(interval, "poll-interval", defaultPollInterval, "Delay between collections. Minimum 100ms")
}

func (w watchOptions) validate(command *cobra.Command) error {
	if w.interval < minPollInterval {
		return errors.New("poll interval must be at least 100ms")
	}
	if command.Flags().Changed("poll-interval") && !w.watch {
		return errors.New("--poll-interval requires --watch")
	}
	return nil
}

// stream samples immediately and never starts another read after a failed
// report. Only styled, interactive text is redrawn. Pipes receive full frames.
func stream[T any](ctx context.Context, w watchOptions, out *ui.Output, format string,
	sample func(context.Context) T, write func(T) error,
) error {
	redraw := w.watch && format == "text" && out.Terminal() && out.Styled()
	for {
		report := sample(ctx)
		if w.watch && ctx.Err() != nil {
			return nil
		}
		if redraw {
			if err := out.WatchHeader(w.interval); err != nil {
				return err
			}
		}
		if err := write(report); err != nil {
			return err
		}
		if !w.watch || !kit.NextSample(ctx, w.interval) {
			return nil
		}
	}
}

func reportResult(label, reason string, exit int) error {
	if exit != 0 {
		return commandResult{code: exit, message: label + " result: " + reason}
	}
	return nil
}
