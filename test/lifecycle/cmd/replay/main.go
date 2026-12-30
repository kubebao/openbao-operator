// Command replay evaluates a recorded decision prefix without starting a
// reconciler. It checks safety at submission, not progress or final state.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "replay:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) != 2 || (args[0] != "voter" && args[0] != "snapshot") {
		return errors.New("usage: replay (voter|snapshot) file.json")
	}
	data, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	var findings []history.Finding
	switch args[0] {
	case "voter":
		trace, err := history.Decode(data)
		if err != nil {
			return err
		}
		findings, err = lifecycle.CheckReleases(trace)
		if err != nil {
			return err
		}
	case "snapshot":
		trace, err := lifecycle.DecodeSnapshot(data)
		if err != nil {
			return err
		}
		findings = []history.Finding{lifecycle.CheckSnapshot(trace.Events)}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(findings); err != nil {
		return err
	}
	if verdict := lifecycle.Verdict(findings); verdict != history.Pass {
		return fmt.Errorf("submission safety: %s", verdict)
	}
	return nil
}
