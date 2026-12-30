package upgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func buildUpgradeExecutorJobAnnotations(runID string) map[string]string {
	return map[string]string{
		"openbao.org/upgrade-action": ExecutorActionRollingStepDownLeader,
		"openbao.org/upgrade-run-id": runID,
	}
}

// ExecutorJobName identifies the rolling attempt across reconciliations.
func ExecutorJobName(cluster *openbaov1alpha1.OpenBaoCluster, runID string) string {
	// Keep the trailing empty field so an interrupted upgrade finds its original Job.
	payload := fmt.Sprintf("%s|%s|%s|%s|", cluster.Name, ExecutorActionRollingStepDownLeader, runID, portworkload.StableVoterRevision(cluster))
	sum := sha256.Sum256([]byte(payload))
	suffix := hex.EncodeToString(sum[:])[:10]

	base := fmt.Sprintf("%s%s-%s", upgradeJobNamePrefix, cluster.Name, ExecutorActionRollingStepDownLeader)
	base = strings.ToLower(base)
	base = strings.ReplaceAll(base, "_", "-")

	maxBaseLen := 63 - 1 - len(suffix)
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
		base = strings.TrimRight(base, "-")
	}

	return fmt.Sprintf("%s-%s", base, suffix)
}
