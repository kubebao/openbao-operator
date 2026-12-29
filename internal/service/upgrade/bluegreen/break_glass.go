package bluegreen

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

// Handle an active hold before any workload or Job reconciliation. Commit
// an acknowledgement on its own pass before attempting another rollback Job.
func (m *Manager) handleBreakGlassAck(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (handled bool, result recon.Result) {
	hold := cluster.Status.BreakGlass
	if hold == nil || !hold.Active {
		return false, recon.Result{}
	}
	if hold.Nonce == "" || cluster.Spec.BreakGlassAck != hold.Nonce {
		logger.Info("Waiting for break glass acknowledgement", "reason", hold.Reason,
			"clusterUID", cluster.UID, "generation", cluster.Generation)
		return true, recon.Result{}
	}

	now := metav1.Now()
	hold.Active = false
	hold.AcknowledgedAt = &now

	logger.Info("Break glass acknowledged; resuming automation", "reason", hold.Reason)
	logging.LogAuditEvent(logger, logging.EventBreakGlassAcknowledged, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"reason":            string(hold.Reason),
	})
	m.emitNormalEvent(cluster, ReasonBreakGlassAcknowledged, "Break glass acknowledged for reason %s", hold.Reason)

	if bg := cluster.Status.BlueGreen; bg != nil && rollbackHeldAt(bg.Phase, hold.Reason) {
		bg.RollbackAttempt++
		bg.JobFailureCount = 0
		bg.LastJobFailure = ""
	}
	return true, requeueShort()
}

const breakGlassNonceBytes = 16

func rollbackRunID(bg *openbaov1alpha1.BlueGreenStatus) string {
	if bg == nil {
		return "rollback"
	}
	runID := "rollback"
	if bg.RollbackAttempt > 0 {
		runID = fmt.Sprintf("rollback-retry-%d", bg.RollbackAttempt)
	}
	return operationScopedRunID(bg.OperationID, runID)
}

func rollbackHeldAt(phase openbaov1alpha1.BlueGreenPhase, reason openbaov1alpha1.BreakGlassReason) bool {
	return (phase == openbaov1alpha1.PhaseRollingBack && reason == openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed) ||
		(phase == openbaov1alpha1.PhaseRollbackCleanup && reason == openbaov1alpha1.BreakGlassReasonRollbackCleanupPeerRemovalFailed)
}

func (m *Manager) enterBreakGlassRollbackConsensusRepairFailed(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, jobName string) {
	m.enterBreakGlassForRollbackJobFailure(
		logger,
		cluster,
		jobName,
		openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed,
		"Rollback consensus repair Job %s failed; manual intervention required",
		[]string{
			fmt.Sprintf("Inspect rollback Job logs: kubectl -n %s logs job/%s", cluster.Namespace, jobName),
			fmt.Sprintf("Inspect pod status: kubectl -n %s get pods -l %s=%s -o wide", cluster.Namespace, constants.LabelOpenBaoCluster, cluster.Name),
			fmt.Sprintf("Attempt to identify Raft leader: kubectl -n %s exec -it %s-0 -- bao operator raft list-peers", cluster.Namespace, cluster.Name),
			"Perform any required Raft recovery steps (peer removal, snapshot restore) per the user-guide runbook.",
		},
		"Break glass entered after rollback consensus repair Job %s failed",
	)
}

func (m *Manager) enterBreakGlassRollbackCleanupPeerRemovalFailed(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, jobName string) {
	m.enterBreakGlassForRollbackJobFailure(
		logger,
		cluster,
		jobName,
		openbaov1alpha1.BreakGlassReasonRollbackCleanupPeerRemovalFailed,
		"Rollback cleanup peer-removal Job %s failed; manual intervention required",
		[]string{
			fmt.Sprintf("Inspect rollback cleanup Job logs: kubectl -n %s logs job/%s", cluster.Namespace, jobName),
			fmt.Sprintf("Inspect pod status: kubectl -n %s get pods -l %s=%s -o wide", cluster.Namespace, constants.LabelOpenBaoCluster, cluster.Name),
			fmt.Sprintf("Inspect remaining Raft peers from the Blue leader: kubectl -n %s exec -it %s-0 -- bao operator raft list-peers", cluster.Namespace, cluster.Name),
			"Remove any stale Green peers manually if required, then verify the Blue cluster is healthy before resuming automation.",
		},
		"Break glass entered after rollback cleanup peer-removal Job %s failed",
	)
}

func (m *Manager) enterBreakGlassForRollbackJobFailure(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
	reason openbaov1alpha1.BreakGlassReason,
	messageFormat string,
	steps []string,
	eventMessageFormat string,
) {
	if cluster.Status.BreakGlass != nil && cluster.Status.BreakGlass.Active {
		return
	}

	now := metav1.Now()
	nonce := newBreakGlassNonce()
	message := fmt.Sprintf(messageFormat, jobName)
	steps = append(steps,
		fmt.Sprintf("Acknowledge break glass to retry rollback automation: kubectl -n %s patch openbaocluster %s --type merge -p '{\"spec\":{\"breakGlassAck\":\"%s\"}}'", cluster.Namespace, cluster.Name, nonce),
	)

	cluster.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
		Active:    true,
		Reason:    reason,
		Message:   message,
		Nonce:     nonce,
		EnteredAt: &now,
		Steps:     steps,
	}
	logging.LogAuditEvent(logger, logging.EventBreakGlassEntered, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"reason":            string(reason),
		"job":               jobName,
	})
	m.emitWarningEvent(cluster, ReasonBreakGlassEntered, eventMessageFormat, jobName)
}

func newBreakGlassNonce() string {
	buf := make([]byte, breakGlassNonceBytes)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
}
