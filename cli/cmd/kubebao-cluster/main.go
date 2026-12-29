// Command kubebao-cluster inspects OpenBao clusters through Kubernetes.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/kubebao/openbao-operator-cli/clikit"

	"github.com/kubebao/openbao-operator/cli/internal/cli"
)

func main() {
	inv, err := clikit.Receive("cluster")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
	// Let writes to a closed pipe return an error so report delivery exits 1.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx, inv, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	signal.Stop(pipe)
	os.Exit(code)
}
