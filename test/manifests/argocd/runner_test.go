package argocd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHealthCheckRunnerStopsAtArgoCDDeadline(t *testing.T) {
	start := time.Now()
	_, err := runHealthCheck("while true do end", nil)
	require.ErrorContains(t, err, context.DeadlineExceeded.Error())
	require.Less(t, time.Since(start), 2*luaTimeout)
}

func TestHealthCheckRunnerRejectsTablesArgoCDCannotDecode(t *testing.T) {
	for name, script := range map[string]string{
		"numeric message": `return { status = "Healthy", message = 3 }`,
		"numeric key":     `return { status = "Healthy", message = "ready", "extra" }`,
		"missing status":  `return { message = "ready" }`,
		"table status":    `return { status = { "Healthy" } }`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runHealthCheck(script, nil)
			require.Error(t, err)
		})
	}
}

func TestHealthCheckRunnerAcceptsAbsentMessage(t *testing.T) {
	health, err := runHealthCheck(`return { status = "Healthy" }`, nil)
	require.NoError(t, err)
	require.Equal(t, healthStatus{Status: "Healthy"}, health)
}
