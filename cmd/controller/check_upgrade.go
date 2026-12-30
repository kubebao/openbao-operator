package controller

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/entrypoint"
)

// CheckUpgrade runs the read-only installation check without starting a manager.
func CheckUpgrade(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("check-upgrade", flag.ContinueOnError)
	config := flags.String("kubeconfig", "", "Path to the Kubernetes client configuration.")
	namespace := flags.String("namespace", "", "Check one tenant namespace. Defaults to all namespaces.")
	if err := flags.Parse(args); err != nil {
		return &entrypoint.UsageError{Err: err}
	}
	if flags.NArg() != 0 || (*namespace != "" && len(validation.IsDNS1123Label(*namespace)) != 0) {
		return &entrypoint.UsageError{Err: fmt.Errorf("use check-upgrade [--kubeconfig FILE] [--namespace NAME]")}
	}
	cfg, err := entrypoint.LoadConfig(*config)
	if err != nil {
		return fmt.Errorf("load Kubernetes configuration: %w", err)
	}
	cfg.Timeout = 30 * time.Second
	reader, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create upgrade check client: %w", err)
	}
	n, err := app.CheckUpgrade(ctx, reader, *namespace)
	if err != nil {
		return fmt.Errorf("operator upgrade blocked: %w", err)
	}
	scope := "all namespaces"
	if *namespace != "" {
		scope = "namespace " + *namespace
	}
	_, err = fmt.Fprintf(os.Stdout,
		"Verified RollingUpdate compatibility for %d OpenBaoCluster resources in %s.\n", n, scope)
	return err
}
