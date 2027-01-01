// Package bootstrap prepares the configuration and Kubernetes resources
// that OpenBao needs before the workload starts.
//
// [Manager.PrepareWorkload] checks the unseal inputs, renders config.hcl
// and prepares self-init requests and any managed storage for the ACME
// cache or audit files. The workload manager publishes the configuration
// when it accepts the Pod template.
//
// For a replacement voter, [Manager.PublishedVoterInputsReady] checks the
// inputs referenced by the published template. The latest spec can already
// name a different seal provider. This check must never generate new
// unseal material for the existing installation.
package bootstrap
