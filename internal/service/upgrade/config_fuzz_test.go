package upgrade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func FuzzLoadUpgradeExecutorConfig(f *testing.F) {
	tmpDir := f.TempDir()
	jwtPath := filepath.Join(tmpDir, "upgrade.jwt")
	caPath := filepath.Join(tmpDir, "ca.crt")
	if err := os.WriteFile(jwtPath, []byte("jwt-token"), 0o600); err != nil {
		f.Fatalf("failed to write JWT token file: %v", err)
	}
	if err := os.WriteFile(caPath, []byte("ca-data"), 0o600); err != nil {
		f.Fatalf("failed to write CA file: %v", err)
	}

	f.Add("default", "openbao", "3", ExecutorActionRollingStepDownLeader, "upgrade-role", "", "10m")
	f.Add("ns", "cluster", "5", ExecutorActionRollingStepDownLeader, "role", "serving", "2m")
	f.Add("ns", "cluster", "3", "unknown", "role", "rev", "10m")
	f.Add("", "cluster", "x", "", "", "", "forever")

	f.Fuzz(func(t *testing.T, namespace, clusterName, replicas, action, jwtRole, revision, timeout string) {
		t.Setenv(constants.EnvClusterNamespace, sanitizeUpgradeConfigText(namespace))
		t.Setenv(constants.EnvClusterName, sanitizeUpgradeConfigText(clusterName))
		t.Setenv(constants.EnvClusterReplicas, sanitizeUpgradeConfigText(replicas))
		t.Setenv(constants.EnvUpgradeAction, sanitizeUpgradeConfigText(action))
		t.Setenv(constants.EnvUpgradeJWTAuthRole, sanitizeUpgradeConfigText(jwtRole))
		t.Setenv(constants.EnvOpenBaoJWTAuthStrategy, "")
		t.Setenv(constants.EnvJWTTokenPath, jwtPath)
		t.Setenv(constants.EnvTLSCAPath, caPath)
		t.Setenv(constants.EnvUpgradeVoterRevision, sanitizeUpgradeConfigText(revision))
		t.Setenv(constants.EnvUpgradeTimeout, sanitizeUpgradeConfigText(timeout))

		cfg, err := LoadExecutorConfig()
		if err == nil {
			if cfg == nil {
				t.Fatalf("successful config load returned nil config")
			}
			if strings.TrimSpace(cfg.ClusterNamespace) == "" || strings.TrimSpace(cfg.ClusterName) == "" {
				t.Fatalf("successful config load requires cluster identity fields")
			}
			if strings.TrimSpace(cfg.JWTAuthRole) == "" {
				t.Fatalf("successful config load requires JWT auth role")
			}
			if cfg.Action != ExecutorActionRollingStepDownLeader || cfg.VoterRevision != strings.TrimSpace(sanitizeUpgradeConfigText(revision)) {
				t.Fatal("loaded a different action or voter pool")
			}
			_ = cfg.Validate()
		}
	})
}

func sanitizeUpgradeConfigText(input string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(input, "\x00", ""))
	if len(trimmed) > 128 {
		return trimmed[:128]
	}
	return trimmed
}
