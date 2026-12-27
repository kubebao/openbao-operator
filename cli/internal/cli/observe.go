package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/operations"
)

func newObserveCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	access := term.access(info)
	options := control.Options{WaitTimeout: defaultWaitTimeout, PollInterval: defaultPollInterval}
	output := "text"
	command := &cobra.Command{
		Use: "observe --request-file FILE", Short: "Verify a saved control request with reads only",
		Long: "Read later evidence for a request saved before submission with --request-file.\n" +
			"The original cluster origin, UID, field value, and restart marker remain pinned.\n" +
			"This command never submits a change or resumes reconciliation. A saved request records\n" +
			"intent; it does not prove API acceptance or attribute the current state to that request.",
		Example: "  kubebao cluster observe --request-file restart.json --wait",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if !options.Wait && (command.Flags().Changed("wait-timeout") || command.Flags().Changed("poll-interval")) {
				return errors.New("--wait-timeout and --poll-interval require --wait")
			}
			if err := validateWait(options); err != nil {
				return err
			}
			if options.RequestFile == "" {
				return errors.New("--request-file must name a saved request")
			}
			if term.binding != nil {
				if err := term.selectCluster(&access, nil); err != nil {
					return err
				}
			}
			request, err := control.ReadRequest(command.Context(), options.RequestFile)
			if err != nil {
				return err
			}
			id := request.Target().Identity
			if access.Name != "" && access.Name != id.Name || access.Namespace != "" && access.Namespace != id.Namespace ||
				access.APIGroup != "" && access.APIGroup != id.Group {
				return errors.New("cluster name, namespace and API group must match the saved request")
			}
			access.Name, access.Namespace, access.APIGroup = id.Name, id.Namespace, id.Group
			client, err := collect.NewClient(access)
			if err != nil {
				return err
			}
			progress := waitProgress(term.stderr(), &options)
			defer progress.Clear()
			return writeObservation(command, term, client, request, options, output)
		},
	}
	addKubernetesFlags(command, &access)
	flags := command.Flags()
	flags.Lookup("namespace").Usage = "Namespace from the saved request; supplied values must match"
	flags.Lookup("api-group").Usage = "API group from the saved request; supplied values must match"
	kit.StringOnce(command, &options.RequestFile, "request-file", "", "Original request file created before submission")
	kit.StringOnce(command, &output, "output", "o", "Output format", "text", "json")
	flags.BoolVar(&options.Wait, "wait", false, "Poll with reads until the saved request is observed or blocked")
	flags.DurationVar(&options.WaitTimeout, "wait-timeout", options.WaitTimeout, "Maximum duration of observation")
	addPollInterval(command, &options.PollInterval)
	return command
}

func writeObservation(command *cobra.Command, term *terminal, client *collect.Client,
	request control.Request, options control.Options, output string,
) error {
	out := term.stdout(command)
	text := control.TextOptions{Width: out.Width()}
	code, result := 0, ""
	var err error
	started := time.Now().UTC()
	if request.Restart != nil {
		report := control.ObserveRestart(command.Context(), client, *request.Restart, options)
		code, result = report.ExitCode, report.ResultCode
		if output == "json" {
			err = writeRestartJSON(command, started, report)
		} else {
			err = control.WriteRestartText(out, report, text)
		}
	} else {
		options.Control, options.Enabled = request.Control.Control, request.Control.Enabled
		report := control.Observe(command.Context(), client, *request.Control, options)
		code, result = report.ExitCode, report.ResultCode
		if output == "json" {
			err = writeControlJSON(command, started, report)
		} else {
			err = control.WriteText(out, report, options, text)
		}
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return term.delivered(commandResult{code: code, message: "observation result: " + result})
	}
	return nil
}

func validateWait(options control.Options) error {
	if options.WaitTimeout <= 0 || options.PollInterval < minPollInterval {
		return errors.New("wait timeout must be positive and poll interval must be at least 100ms")
	}
	return nil
}

// waitProgress shows a transient line on an interactive standard error while --wait polls.
func waitProgress(stderr *render.Output, options *control.Options) *render.Progress {
	if !options.Wait || !stderr.Terminal() || !stderr.Styled() {
		return nil
	}
	progress, started := render.NewProgress(stderr), time.Now()
	options.Observe = func(assessment operations.Assessment) {
		text := fmt.Sprintf(
			"Waiting for the operator (%s of %s)",
			render.Duration(time.Since(started)),
			render.Duration(options.WaitTimeout),
		)
		if reasons := control.Reasons(&assessment); reasons != "" {
			text += ": " + reasons
		}
		progress.Update(text)
	}
	return progress
}
