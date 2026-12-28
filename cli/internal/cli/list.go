package cli

import (
	"context"
	"errors"
	"io"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"
	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/status"
	"github.com/kubebao/openbao-operator/client/diagnose"
)

// listReport is the command envelope for list. Each cluster carries its projected observation and status attention.
type listReport struct {
	envelope
	AllNamespaces bool                     `json:"allNamespaces"`
	Clusters      []evidence.ListedCluster `json:"clusters"`
}

// makeListReport applies the status rules to each cluster on its own, so a rejected cluster does not hide the others.
func makeListReport(list evidence.Snapshot, allNamespaces bool) listReport {
	report := listReport{
		envelope:      newEnvelope("cluster list", scopeFrom(list), list.ResultCode),
		AllNamespaces: allNamespaces, Clusters: []evidence.ListedCluster{},
	}
	if list.NormalizedEvidence == nil {
		return report
	}
	for _, input := range list.NormalizedEvidence.Clusters {
		cluster := makeStatusReport(evidence.Snapshot{
			ResultCode: "completed", CompletedAt: list.CompletedAt,
			Observation:        &evidence.Observation{Cluster: input.Observation},
			NormalizedEvidence: &diagnose.Capture{Clusters: []diagnose.ClusterInput{input}},
		})
		report.Findings = append(report.Findings, cluster.Findings...)
		report.missing(cluster.MissingEvidence...)
		if cluster.ExitCode == 3 && report.ExitCode == 0 {
			report.incomplete("invalid_resource")
		}
		report.Clusters = append(report.Clusters, evidence.ListedCluster{
			Namespace: input.Subject.Namespace, Name: input.Subject.Name, UID: input.Subject.UID,
			ValidationPath: cluster.ValidationPath, Observation: cluster.Observation,
		})
	}
	return report
}

func newListCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	options := term.access(info)
	var verbose bool
	allNamespaces := false
	command := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List OpenBao clusters and what the operator reports for each",
		Long: "List the OpenBaoClusters in a namespace, or in every namespace with --all-namespaces, with\n" +
			"their version, voter readiness, availability, controls, backup age, and status attention.\n\n" +
			"List reads only OpenBaoCluster resources. It needs list permission on openbaoclusters in the\n" +
			"selected namespace, or across the cluster with --all-namespaces.",
		Example: "  kubebao cluster list -n security\n" +
			"  kubebao cluster list -A\n" +
			"  kubebao cluster list -A -o json | jq -r '.clusters[].name'",
		Args: cobra.NoArgs,
	}
	addKubernetesFlags(command, &options)
	command.Flags().BoolVarP(&allNamespaces, "all-namespaces", "A", false, "List clusters in every namespace")
	command.Flags().BoolVarP(&verbose, "verbose", "v", false, "Include identities, evidence fields, and interpretation limits")
	kit.Report(command, func(ctx context.Context) (listReport, error) {
		if term.binding != nil {
			return listReport{}, errors.New(
				"list cannot select one named target. Use status for that cluster or omit --target to list a namespace",
			)
		}
		client, err := collect.NewListClient(options)
		if err != nil {
			return listReport{}, err
		}
		return makeListReport(client.List(ctx, allNamespaces), allNamespaces), nil
	}, func(report listReport) int {
		term.result = commandResult{code: report.ExitCode, message: "list result: " + report.ResultCode}
		return report.ExitCode
	}, func(writer io.Writer, report listReport) error {
		out := ui.NewOutput(writer, term.mode(), term.environ)
		return status.WriteList(out, status.ListView{
			Target: report.Target.Target, AllNamespaces: report.AllNamespaces, ResultCode: report.ResultCode, Rows: report.Clusters,
			Collection: report.Collection, CompletedAt: report.CompletedAt, Width: out.Width(), Verbose: verbose,
		})
	})
	command.MarkFlagsMutuallyExclusive("namespace", "all-namespaces")
	return command
}
