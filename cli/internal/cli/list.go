package cli

import (
	"context"
	"errors"
	"io"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/cli/internal/status"
)

// listReport is the command envelope for list. Each cluster carries its projected observation and status attention.
type listReport struct {
	envelope
	AllNamespaces bool            `json:"allNamespaces"`
	Clusters      []listedCluster `json:"clusters"`
}

type listedCluster struct {
	Namespace      string                `json:"namespace"`
	Name           string                `json:"name"`
	UID            string                `json:"uid"`
	ValidationPath string                `json:"validationPath,omitempty"`
	Observation    *evidence.Observation `json:"observation"`
}

func makeListReport(list evidence.ClusterList) listReport {
	scope := reportScope{
		reportInterval: reportInterval{
			list.StartedAt,
			list.CompletedAt,
		},
		Target:     reportTarget{Target: list.Target},
		Collection: list.Collection,
	}
	report := listReport{
		envelope:      newEnvelope("cluster list", scope, list.ResultCode),
		AllNamespaces: list.AllNamespaces, Clusters: []listedCluster{},
	}
	for _, snapshot := range list.Clusters {
		cluster := makeStatusReport(snapshot)
		report.Findings = append(report.Findings, cluster.Findings...)
		report.missing(cluster.MissingEvidence...)
		if cluster.ExitCode == 3 && report.ExitCode == 0 {
			report.incomplete("invalid_resource")
		}
		report.Clusters = append(report.Clusters, listedCluster{
			Namespace: snapshot.Target.Namespace, Name: snapshot.Target.Name, UID: snapshot.Target.UID,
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
		return makeListReport(client.List(ctx, allNamespaces)), nil
	}, func(report listReport) int {
		term.result = commandResult{code: report.ExitCode, message: "list result: " + report.ResultCode}
		return report.ExitCode
	}, func(writer io.Writer, report listReport) error {
		out := render.NewOutput(writer, term.mode(), term.environ)
		view := listView(report, out.Width())
		view.Verbose = verbose
		return status.WriteList(out, view)
	})
	command.MarkFlagsMutuallyExclusive("namespace", "all-namespaces")
	return command
}

func listView(report listReport, width int) status.ListView {
	view := status.ListView{
		Target: report.Target.Target, AllNamespaces: report.AllNamespaces, ResultCode: report.ResultCode,
		Collection: report.Collection, Width: width, CompletedAt: report.CompletedAt,
	}
	for _, c := range report.Clusters {
		view.Rows = append(view.Rows, status.ListRow{
			Namespace: c.Namespace, Name: c.Name, UID: c.UID, Observation: c.Observation, Rejected: c.ValidationPath != "",
		})
	}
	return view
}
