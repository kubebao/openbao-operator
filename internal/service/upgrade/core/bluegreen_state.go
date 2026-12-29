package core

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// CurrentBlueGreenPhase returns the current blue/green phase, defaulting to Idle.
func CurrentBlueGreenPhase(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.BlueGreenPhase {
	if cluster == nil || cluster.Status.BlueGreen == nil {
		return openbaov1alpha1.PhaseIdle
	}
	return cluster.Status.BlueGreen.Phase
}

// IsBlueGreenRollbackSet reports whether rollback tracking has started.
func IsBlueGreenRollbackSet(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster != nil &&
		cluster.Status.BlueGreen != nil &&
		cluster.Status.BlueGreen.RollbackStartTime != nil
}

// BlueGreenUpgradeState reports whether a blue/green upgrade is active and needed.
func BlueGreenUpgradeState(cluster *openbaov1alpha1.OpenBaoCluster) (upgradeActive bool, upgradeNeeded bool) {
	return CurrentBlueGreenPhase(cluster) != openbaov1alpha1.PhaseIdle,
		cluster != nil && cluster.Status.CurrentVersion != "" && cluster.Spec.Version != cluster.Status.CurrentVersion
}

// BlueGreenStartEventPending reports whether the start event should still be emitted.
func BlueGreenStartEventPending(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster == nil ||
		cluster.Status.BlueGreen == nil ||
		cluster.Status.BlueGreen.OperationID == ""
}

// InitializeBlueGreenManualPromotion snapshots the current auto-promote mode for a new upgrade.
func InitializeBlueGreenManualPromotion(cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster == nil ||
		cluster.Status.BlueGreen == nil ||
		cluster.Spec.Upgrade == nil ||
		cluster.Status.BlueGreen.GreenRevision != "" ||
		cluster.Status.BlueGreen.OperationID != "" {
		return
	}

	cluster.Status.BlueGreen.ManualPromotionRequired = cluster.Spec.Upgrade.BlueGreen != nil &&
		!cluster.Spec.Upgrade.BlueGreen.AutoPromote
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
	if status.ValidationHook == nil {
		status.OperationID = ""
	}
}

// FinalizeBlueGreenTerminalState applies the shared status transition for a
// completed or aborted blue/green flow.
func FinalizeBlueGreenTerminalState(cluster *openbaov1alpha1.OpenBaoCluster, promoteGreenToBlue bool) {
	if cluster == nil || cluster.Status.BlueGreen == nil {
		return
	}

	if promoteGreenToBlue {
		cluster.Status.BlueGreen.BlueRevision = cluster.Status.BlueGreen.GreenRevision
		cluster.Status.BlueGreen.BlueControllerRevision = ""
		PromoteBlueGreenTarget(cluster)
	}

	ResetBlueGreenTransientState(cluster.Status.BlueGreen)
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
func PromoteBlueGreenTarget(cluster *openbaov1alpha1.OpenBaoCluster) {
	status := cluster.Status.BlueGreen
	if status.GreenImage != "" {
		status.BlueImage = status.GreenImage
	}
	if status.GreenReplicas > 0 {
		status.BlueReplicas = status.GreenReplicas
	}
}
