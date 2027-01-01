//go:build e2e

// Package e2e exercises an installed operator against a Kubernetes cluster.
//
// The Ginkgo scenarios use the framework package for tenant setup and
// cleanup and the helpers package for interactions with OpenBao and
// external services. Build the suite with the e2e tag.
package e2e
