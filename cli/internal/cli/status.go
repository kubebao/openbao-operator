package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
)

type commandResult struct {
	code    int
	message string
}

func (r commandResult) Error() string { return r.message }
func (r commandResult) ExitCode() int { return r.code }

func newStatusCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	options := term.access(info)
	var display displayOptions
	var watch watchOptions
	command := &cobra.Command{
		Use:   "status [NAME]",
		Short: "Show what the operator reports for a cluster",
		Long: "Show what the operator reports for one OpenBaoCluster: versions, replicas, availability,\n" +
			"active controls, backups, and upgrades.\n\n" +
			"Status reads only the OpenBaoCluster resource. It does not read Pods or contact OpenBao;\n" +
			"use doctor to also check StatefulSets, Pods, and restores. Watch mode refreshes until\n" +
			"interrupted and stops if the resource is deleted or replaced.",
		Example: "  kubebao cluster status prod -n security\n" +
			"  kubebao cluster status prod -n security --verbose\n" +
			"  kubebao cluster status prod -n security --watch\n" +
			"  kubebao cluster status prod -n security -o json | jq .observation.voters",
		Args: cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := watch.validate(command); err != nil {
				return err
			}
			client, err := term.live(options, args)
			if err != nil {
				return err
			}
			out := term.stdout(command)
			return term.delivered(stream(command.Context(), watch, out, display.output, func(ctx context.Context) statusReport {
				return makeStatusReport(client.Collect(ctx))
			}, func(report statusReport) error {
				if err := writeStatus(out, report, display.output, display.verbose); err != nil {
					return err
				}
				return reportResult("status", report.ResultCode, report.ExitCode)
			}))
		},
	}
	addKubernetesFlags(command, &options)
	display.addFlags(command)
	watch.addFlags(command)
	return command
}
