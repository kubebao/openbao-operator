package raftops

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestLoadExecutorConfig(t *testing.T) {
	dir := t.TempDir()
	token, ca := filepath.Join(dir, "token"), filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(token, []byte("  my-token  \n"), 0o600))
	require.NoError(t, os.WriteFile(ca, []byte("test-ca-data\n"), 0o600))
	t.Setenv(constants.EnvClusterNamespace, "  team-a  ")
	t.Setenv(constants.EnvClusterName, "  demo  ")
	t.Setenv(constants.EnvClusterReplicas, " 5 ")
	t.Setenv(constants.EnvUpgradeAction, ExecutorActionRollingStepDownLeader)
	t.Setenv(constants.EnvUpgradeJWTAuthRole, "  upgrade-role  ")
	t.Setenv(constants.EnvJWTTokenPath, token)
	t.Setenv(constants.EnvTLSCAPath, ca)
	for _, key := range []string{
		constants.EnvUpgradeVoterRevision, constants.EnvUpgradeTimeout, constants.EnvOpenBaoJWTAuthStrategy,
		constants.EnvTLSServerName, constants.EnvClientQPS, constants.EnvClientBurst,
		constants.EnvClientCircuitBreakerFailureThreshold, constants.EnvClientCircuitBreakerOpenDuration,
	} {
		t.Setenv(key, "")
	}

	t.Run("original pool and client defaults", func(t *testing.T) {
		cfg, err := LoadExecutorConfig()
		require.NoError(t, err)
		require.Equal(t, &ExecutorConfig{
			ClusterNamespace: "team-a", ClusterName: "demo", ClusterReplicas: 5, Action: ExecutorActionRollingStepDownLeader,
			JWTAuthRole: "upgrade-role", JWTToken: "my-token", JWTAuthStrategy: "inline",
			TLSCACert: []byte("test-ca-data\n"), Timeout: 10 * time.Minute,
		}, cfg)
		require.NoError(t, cfg.Validate())
	})

	t.Run("retained pool and explicit limits", func(t *testing.T) {
		t.Setenv("UPGRADE_BLUE_REVISION", "  serving-v2  ")
		t.Setenv(constants.EnvTLSCAPath, "")
		t.Setenv(constants.EnvTLSServerName, " demo.ns.svc ")
		t.Setenv(constants.EnvUpgradeTimeout, " 2m30s ")
		t.Setenv(constants.EnvClientQPS, " 3.25 ")
		t.Setenv(constants.EnvClientBurst, " 15 ")
		t.Setenv(constants.EnvClientCircuitBreakerFailureThreshold, " 9 ")
		t.Setenv(constants.EnvClientCircuitBreakerOpenDuration, " 1m ")
		t.Setenv(constants.EnvOpenBaoJWTAuthStrategy, " standard ")
		cfg, err := LoadExecutorConfig()
		require.NoError(t, err)
		require.Equal(t, &ExecutorConfig{
			ClusterNamespace: "team-a", ClusterName: "demo", ClusterReplicas: 5, Action: ExecutorActionRollingStepDownLeader,
			JWTAuthRole: "upgrade-role", JWTToken: "my-token", JWTAuthStrategy: "standard",
			TLSServerName: "demo.ns.svc", VoterRevision: "serving-v2", Timeout: 150 * time.Second,
			ClientQPS: 3.25, ClientBurst: 15, ClientCircuitBreakerFailureThreshold: 9, ClientCircuitBreakerOpenDuration: time.Minute,
		}, cfg)
		require.NoError(t, cfg.Validate())
	})

	t.Run("unsupported action fails before reading credentials", func(t *testing.T) {
		t.Setenv(constants.EnvUpgradeAction, "bluegreen-repair-consensus")
		t.Setenv(constants.EnvJWTTokenPath, filepath.Join(dir, "missing.jwt"))
		cfg, err := LoadExecutorConfig()
		require.ErrorContains(t, err, "unsupported action")
		require.Nil(t, cfg)
	})

	for _, key := range []string{
		constants.EnvClusterNamespace, constants.EnvClusterName, constants.EnvClusterReplicas,
		constants.EnvUpgradeAction, constants.EnvUpgradeJWTAuthRole,
	} {
		t.Run("missing "+key, func(t *testing.T) {
			t.Setenv(key, " ")
			_, err := LoadExecutorConfig()
			require.ErrorContains(t, err, key+" environment variable is required")
		})
	}
	for _, key := range []string{
		constants.EnvClusterReplicas, constants.EnvOpenBaoJWTAuthStrategy, constants.EnvUpgradeTimeout,
		constants.EnvClientQPS, constants.EnvClientBurst, constants.EnvClientCircuitBreakerFailureThreshold,
		constants.EnvClientCircuitBreakerOpenDuration,
	} {
		t.Run("invalid "+key, func(t *testing.T) {
			t.Setenv(key, "invalid")
			_, err := LoadExecutorConfig()
			require.ErrorContains(t, err, "invalid "+key)
		})
	}
	for _, tc := range []struct{ key, errorText string }{
		{constants.EnvJWTTokenPath, "failed to read JWT token"},
		{constants.EnvTLSCAPath, "failed to read TLS CA certificate"},
	} {
		t.Run("missing file for "+tc.key, func(t *testing.T) {
			t.Setenv(tc.key, filepath.Join(dir, "missing"))
			_, err := LoadExecutorConfig()
			require.ErrorContains(t, err, tc.errorText)
		})
	}
}
