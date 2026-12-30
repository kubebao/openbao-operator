package core

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// CurrentBlueGreenPhase returns the current blue/green phase, defaulting to Idle.
func CurrentBlueGreenPhase(status *openbaov1alpha1.BlueGreenStatus) openbaov1alpha1.BlueGreenPhase {
	if status == nil {
		return openbaov1alpha1.PhaseIdle
	}
	return status.Phase
}

// InitializeBlueGreenManualPromotion snapshots the promotion policy before
// issuing an operation ID. A resumed upgrade keeps the accepted policy.
func InitializeBlueGreenManualPromotion(status *openbaov1alpha1.BlueGreenStatus, config *openbaov1alpha1.UpgradeConfig) {
	if status == nil || config == nil || status.GreenRevision != "" || status.OperationID != "" {
		return
	}
	status.ManualPromotionRequired = config.BlueGreen != nil && !config.BlueGreen.AutoPromote
}

// AdvanceBlueGreenPhase starts a new phase timer and clears per-phase job
// failures. Advancing to Idle clears the timer without clearing operation state.
func AdvanceBlueGreenPhase(status *openbaov1alpha1.BlueGreenStatus, phase openbaov1alpha1.BlueGreenPhase) {
	if status == nil {
		return
	}
	status.Phase = phase
	status.StartTime = nil
	if phase != openbaov1alpha1.PhaseIdle {
		now := metav1.Now()
		status.StartTime = &now
	}
	status.JobFailureCount = 0
	status.LastJobFailure = ""
}

// BeginBlueGreenRollback starts the rollback timer while retaining the phase
// timer and job failure history that led to rollback.
func BeginBlueGreenRollback(status *openbaov1alpha1.BlueGreenStatus, reason string) {
	if status == nil {
		return
	}
	now := metav1.Now()
	status.RollbackReason = reason
	status.RollbackStartTime = &now
	status.Phase = openbaov1alpha1.PhaseRollingBack
}

// ClearBlueGreenRollback drops the retry identity and timer for a settled
// attempt. The upgrade report retains the outcome independently.
func ClearBlueGreenRollback(status *openbaov1alpha1.BlueGreenStatus) {
	status.RollbackReason = ""
	status.RollbackStartTime = nil
	status.RollbackAttempt = 0
}

// ClearSettledRollback removes the stale timer left by older operators only
// after rollback has returned to Idle and discarded the Green revision.
func ClearSettledRollback(status *openbaov1alpha1.BlueGreenStatus) {
	if status != nil && (status.Phase == "" || status.Phase == openbaov1alpha1.PhaseIdle) && status.GreenRevision == "" {
		ClearBlueGreenRollback(status)
	}
}

// ResetBlueGreenTransientState clears in-flight blue/green fields after a terminal transition.
func ResetBlueGreenTransientState(status *openbaov1alpha1.BlueGreenStatus) {
	if status == nil {
		return
	}
	AdvanceBlueGreenPhase(status, openbaov1alpha1.PhaseIdle)
	ClearBlueGreenRollback(status)
	status.GreenRevision = ""
	status.GreenImage = ""
	status.GreenVersion = ""
	status.GreenReplicas = 0
	status.ManualPromotionRequired = false
	status.Commitment = nil
	if status.ValidationHook == nil {
		status.OperationID = ""
	}
}

// FinalizeBlueGreenTerminalState applies the shared status transition for a
// completed or aborted blue/green flow.
func FinalizeBlueGreenTerminalState(status *openbaov1alpha1.BlueGreenStatus, promoteGreenToBlue bool) {
	if status == nil {
		return
	}

	if promoteGreenToBlue {
		status.BlueRevision = status.GreenRevision
		status.BlueControllerRevision = ""
		PromoteBlueGreenTarget(status)
	}

	ResetBlueGreenTransientState(status)
}

// CaptureBlueGreenTarget records the target before any Green resources are created.
func CaptureBlueGreenTarget(cluster *openbaov1alpha1.OpenBaoCluster) {
	status := cluster.Status.BlueGreen
	status.GreenVersion = cluster.Spec.Version
	status.GreenImage = resourceidentity.OpenBaoSpecImage(cluster)
	status.GreenReplicas = cluster.Spec.Replicas
	status.BlueReplicas = cluster.Spec.Replicas
}

// PromoteBlueGreenTarget retains the image and population that actually became stable.
func PromoteBlueGreenTarget(status *openbaov1alpha1.BlueGreenStatus) {
	if status.GreenImage != "" {
		status.BlueImage = status.GreenImage
	}
	if status.GreenReplicas > 0 {
		status.BlueReplicas = status.GreenReplicas
	}
}

// AcknowledgeBlueGreenHold clears the named hold. The decision to run the
// next rollback attempt belongs to a later reconciliation.
func AcknowledgeBlueGreenHold(s *openbaov1alpha1.OpenBaoClusterStatus, answer string, at *metav1.Time) bool {
	hold := s.BreakGlass
	if hold == nil || !hold.Active || answer == "" || answer != hold.Nonce || at == nil {
		return false
	}
	hold.Active = false
	hold.AcknowledgedAt = at
	if bg := s.BlueGreen; bg != nil && rollbackHeldAt(bg.Phase, hold.Reason) {
		bg.RollbackAttempt++
		bg.JobFailureCount = 0
		bg.LastJobFailure = ""
	}
	return true
}
func rollbackHeldAt(phase openbaov1alpha1.BlueGreenPhase, reason openbaov1alpha1.BreakGlassReason) bool {
	return (phase == openbaov1alpha1.PhaseRollingBack && reason == openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed) ||
		(phase == openbaov1alpha1.PhaseRollbackCleanup && reason == openbaov1alpha1.BreakGlassReasonRollbackCleanupPeerRemovalFailed)
}
