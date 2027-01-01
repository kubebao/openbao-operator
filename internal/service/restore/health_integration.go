//go:build integration

package restore

import (
	"context"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// WithIntegrationHealthReader supplies the Pod health responses that envtest
// cannot serve. Keep discovery, trust resolution and the Kubernetes reads live.
func (m *Manager) WithIntegrationHealthReader(
	read func(context.Context, portopenbao.ClientConfig) (*portopenbao.HealthStatus, error),
) *Manager {
	m.readHealth = read
	return m
}
