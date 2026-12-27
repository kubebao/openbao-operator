package cli

import (
	"errors"
	"strconv"
	"strings"
	"time"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/operations"
)

func newPauseCommand(info buildinfo.Info, term *terminal, paused bool) *cobra.Command {
	cmd := &cobra.Command{
		Use: "resume", Short: "Resume operator reconciliation for a cluster",
		Long: "Set spec.paused=false on one OpenBaoCluster. Resuming leaves maintenance mode unchanged.",
	}
	if paused {
		cmd.Use, cmd.Short = "pause", "Pause operator reconciliation for a cluster"
		cmd.Long = "Set spec.paused=true on one OpenBaoCluster. Work already in progress can finish.\n" +
			"OpenBao, running Jobs and configuration enforcement can continue. Maintenance stays independent."
	}
	addControl(cmd, info, term, control.Options{Control: operations.ControlPause, Enabled: paused})
	return cmd
}

func newMaintenanceCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	cmd := &cobra.Command{
		Use: "maintenance", Short: "Enable or disable maintenance mode",
		Long: "Set spec.maintenance.enabled on one OpenBaoCluster. The operator propagates the setting\n" +
			"to its StatefulSets and Pods. Changing maintenance never resumes reconciliation.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	enable := &cobra.Command{
		Use: "enable", Short: "Enable maintenance mode for a cluster",
		Long: "Set spec.maintenance.enabled=true. A paused operator cannot propagate maintenance.",
	}
	disable := &cobra.Command{
		Use: "disable", Short: "Disable maintenance mode for a cluster",
		Long: "Set spec.maintenance.enabled=false. A paused operator cannot clear workload annotations.",
	}
	cmd.AddCommand(enable, disable)
	addControl(enable, info, term, control.Options{Control: operations.ControlMaintenance, Enabled: true})
	addControl(disable, info, term, control.Options{Control: operations.ControlMaintenance})
	return cmd
}

func newRestartCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	cmd := &cobra.Command{
		Use: "restart", Short: "Request a rolling restart managed by the operator",
		Long: "Write a new timestamp to spec.runtime.restartAt. The operator replaces Pods one at a time.\n" +
			"This command never deletes Pods. Pause, a restore hold, an operation lock, break glass and\n" +
			"a blue/green upgrade block restart. Both spec.upgrade.strategy and status.acceptedUpgradeStrategy\n" +
			"must report RollingUpdate for the current generation.\n\n" +
			"With --wait, check the marker and readiness on the UID-linked StatefulSets and Pods.\n" +
			"A converged rollout does not establish serving health or Raft quorum.",
	}
	addControl(cmd, info, term, control.Options{})
	return cmd
}

func addControl(cmd *cobra.Command, info buildinfo.Info, term *terminal, options control.Options) {
	access, output := term.access(info), "text"
	verb := cmd.Name()
	if cmd.HasParent() {
		verb = cmd.Parent().Name() + " " + verb
	}
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if err := checkControlPath(cmd, verb, term.args); err != nil {
			return err
		}
		return cobra.MaximumNArgs(1)(cmd, args)
	}
	cmd.Use += " [NAME] (--dry-run | --submit --request-file FILE)"
	cmd.Long += "\n\nPut control flags after the action. Choose one mode. A server dry run changes nothing.\n" +
		"Submission saves a private plan at a new path, then sends one patch guarded by UID,\n" +
		"resource version and generation. The command never retries the patch. API acceptance\n" +
		"is separate from observation. If the response or output is lost, use observe with\n" +
		"the same file. Do not resubmit."
	prefix, selection := "kubebao cluster ", " prod -n security --context admin --api-group kubebao.org --kubeconfig FILE"
	if term.entry != "" {
		selection = ""
		cmd.Long += "\nSelect --target NAME before cluster. Any supplied identity must match that target."
		if term.binding == nil {
			prefix = strings.Join(render.Invocation(term.entry, "NAME"), " ") + " "
		}
	} else {
		cmd.Long += "\nSpecify the cluster name, --context, --namespace, --api-group and --kubeconfig."
	}
	example := "  " + prefix + verb + selection
	cmd.Example = example + " --dry-run\n" + example + " --submit --request-file request.json --wait"
	addKubernetesFlags(cmd, &access)
	flags := cmd.Flags()
	flags.Lookup("kubeconfig").Usage = "Path to a trusted kubeconfig file (required)"
	flags.Lookup("api-group").Usage = "Cluster API group (kubebao.org or openbao.org)"
	kit.StringOnce(cmd, &output, "output", "o", "Output format", "text", "json")
	kit.StringOnce(cmd, &options.RequestFile, "request-file", "", "New private file for later observation (required with --submit)")
	flags.BoolVar(&options.DryRun, "dry-run", false, "Ask the API server to validate the change without persisting it")
	flags.BoolVar(&options.Submit, "submit", false, "Save the plan and submit one guarded change")
	flags.BoolVar(&options.Wait, "wait", false, "Observe the requested state after submission")
	flags.DurationVar(&options.WaitTimeout, "wait-timeout", defaultWaitTimeout, "Maximum time to wait after submission")
	addPollInterval(cmd, &options.PollInterval)
	for _, name := range []string{"submit", "request-file", "wait", "wait-timeout", "poll-interval"} {
		cmd.MarkFlagsMutuallyExclusive("dry-run", name)
	}
	cmd.MarkFlagsRequiredTogether("submit", "request-file")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		if err := validateControl(cmd, options); err != nil {
			return err
		}
		if term.entry != "" && term.binding == nil {
			return errors.New("select --target NAME before cluster for a hosted control")
		}
		if err := term.selectCluster(&access, args); err != nil {
			return err
		}
		if strings.HasPrefix(access.Kubeconfig, "-") || strings.HasPrefix(access.Context, "-") {
			return errors.New("specify an unambiguous kubeconfig path and context")
		}
		if options.Submit {
			path, err := control.RequestOutput(options.RequestFile)
			if err != nil {
				return err
			}
			options.RequestFile = path
		}
		client, err := collect.NewControlClient(access)
		if err != nil {
			return err
		}
		options.RequestTimeout = access.RequestTimeout
		progress := waitProgress(term.stderr(), &options)
		started := time.Now().UTC()
		if cmd.Name() == "restart" {
			report := control.RunRestart(cmd.Context(), client, options)
			progress.Clear()
			return finishRestart(cmd, term, started, report, output)
		}
		report := control.Run(cmd.Context(), client, options)
		progress.Clear()
		return finishControl(cmd, term, started, report, options, output)
	}
}

// Cobra can mistake a leaf Boolean for a flag that takes a value and then
// select a request filename as the action. Check the original words using only
// inherited flags. ParseAll checks which flags take values without setting them again.
func checkControlPath(cmd *cobra.Command, verb string, args []string) error {
	prefix := pflag.NewFlagSet("", pflag.ContinueOnError)
	prefix.AddFlagSet(cmd.InheritedFlags())
	prefix.SetInterspersed(false)
	for word := range strings.FieldsSeq(verb) {
		err := prefix.ParseAll(args, func(*pflag.Flag, string) error { return nil })
		if err != nil || prefix.ArgsLenAtDash() >= 0 || prefix.Arg(0) != word {
			return errors.New("put control flags after the full action")
		}
		args = prefix.Args()[1:]
	}
	return nil
}

func validateControl(cmd *cobra.Command, options control.Options) error {
	flags := cmd.Flags()
	if options.DryRun == options.Submit || flags.Changed("dry-run") != options.DryRun || flags.Changed("submit") != options.Submit {
		return errors.New("choose exactly one positive mode: --dry-run or --submit")
	}
	if flags.Changed("help") || flags.Changed("wait") && !options.Wait {
		return errors.New("omit false boolean flags on controls")
	}
	// pflag treats the second word of "--submit false" as a positional
	// name. A cluster with that literal name must still be addressable.
	if _, err := strconv.ParseBool(flags.Arg(0)); err == nil && flags.ArgsLenAtDash() != 0 {
		for _, name := range []string{"submit", "dry-run", "wait"} {
			if flag, ok := flags.Lookup(name).Value.(*once); ok && flag.beforeName {
				return errors.New("ambiguous boolean value. Put a boolean-like cluster name before the flags or after --")
			}
		}
	}
	if options.DryRun && (options.Wait || options.RequestFile != "") {
		return errors.New("--dry-run cannot be combined with --wait or --request-file")
	}
	if !options.Wait && (flags.Changed("wait-timeout") || flags.Changed("poll-interval")) {
		return errors.New("--wait-timeout and --poll-interval require --wait")
	}
	return validateWait(options)
}
