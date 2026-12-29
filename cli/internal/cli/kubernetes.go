package cli

import (
	"errors"
	"time"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
)

func addKubernetesFlags(cmd *cobra.Command, options *collect.Options) {
	usage := "Path to kubeconfig. Defaults to standard kubeconfig loading"
	if options.Entry != "" {
		usage = "Path to a trusted kubeconfig file (required for live reads)"
	}
	kit.StringOnce(cmd, &options.Kubeconfig, "kubeconfig", "", usage)
	kit.StringOnce(cmd, &options.Context, "context", "", "Kubernetes context")
	kit.StringOnce(cmd, &options.Namespace, "namespace", "n", "Kubernetes namespace")
	kit.StringOnce(cmd, &options.APIGroup, "api-group", "", "Select the API group if both are served", "kubebao.org", "openbao.org")
	cmd.Flags().
		DurationVar(&options.RequestTimeout, "request-timeout", options.RequestTimeout, "Timeout for Kubernetes evidence collection")
	cmd.ValidArgsFunction = cobra.NoFileCompletions
	_ = cmd.RegisterFlagCompletionFunc("context", cobra.NoFileCompletions)
	_ = cmd.RegisterFlagCompletionFunc("namespace", cobra.NoFileCompletions)
}

func (t *terminal) access(info buildinfo.Info) collect.Options {
	return collect.Options{
		RequestTimeout: 30 * time.Second,
		UserAgent:      "kubebao-cluster/" + info.Version,
		Entry:          t.entry,
		TargetName:     t.targetName(),
	}
}

func (t *terminal) live(options collect.Options, args []string) (*collect.Client, error) {
	if err := t.selectCluster(&options, args); err != nil {
		return nil, err
	}
	return collect.NewClient(options)
}

// Resolve a named target before inspecting local files or loading credentials.
func (t *terminal) selectCluster(options *collect.Options, args []string) error {
	if len(args) != 0 {
		if args[0] == "" {
			return errors.New("cluster name must not be empty")
		}
		options.Name = args[0]
	}
	if b := t.binding; b != nil {
		if options.Name != "" && options.Name != b.Name ||
			options.Namespace != "" && options.Namespace != b.Namespace ||
			options.Context != "" && options.Context != b.Context ||
			options.APIGroup != "" && options.APIGroup != b.APIGroup {
			return errors.New("cluster name, namespace, context and API group must match the selected target")
		}
		options.Name, options.Namespace, options.Context, options.APIGroup = b.Name, b.Namespace, b.Context, b.APIGroup
	}
	if options.Name == "" {
		return errors.New("specify a cluster name or select a named target")
	}
	return nil
}
