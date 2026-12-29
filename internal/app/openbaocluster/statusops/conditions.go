package statusops

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
)

// Publish conditions in a stable order and use one observation time per pass.
func applyAllConditions(
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
	admissionStatus *admission.Status,
	now metav1.Time,
) {
	spec, status := &cluster.Spec, &cluster.Status
	set := func(cond metav1.Condition) {
		cond.ObservedGeneration = cluster.Generation
		cond.LastTransitionTime = now
		meta.SetStatusCondition(&status.Conditions, cond)
	}
	applyPolicyReconciliationCondition(cluster, now, "")
	set(buildInitializedCondition(state.Initialized, state.InitializedKnown))
	set(buildSealedCondition(state.Sealed, state.SealedKnown))
	set(buildLeaderCondition(state.LeaderCount, state.LeaderName))
	set(buildAvailableCondition(spec.Replicas, state.ReadyReplicas))
	set(voterTemplateCondition(status.Voters, spec.Replicas))
	set(buildDegradedCondition(spec, status, state.UpgradeFailed))
	set(buildUpgradingCondition(status, spec.Version))
	set(buildBackupCondition(state.BackupInProgress, state.BackupJobName))
	set(buildUserAccessBootstrapCondition(spec.SelfInit))
	set(buildStorageConfiguredCondition(spec, state))

	desired := desiredReadReplicaCount(spec.ReadReplicas)
	set(buildReadReplicasReadyCondition(desired, state))
	set(buildReadServingAvailableCondition(desired, state))
	membership := buildRaftMembershipReadyCondition(desired, state)
	set(membership)
	if desired > 0 {
		// The legacy condition and the reader-specific condition report the same observation.
		membership.Type = string(openbaov1alpha1.ConditionReadReplicasRegistered)
		set(membership)
	} else {
		meta.RemoveStatusCondition(&status.Conditions, string(openbaov1alpha1.ConditionReadReplicasRegistered))
	}
	set(buildReadReplicasAutopilotHealthyCondition(desired, state))
	set(buildReadReplicaStorageConfiguredCondition(spec, state))

	set(metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionEtcdEncryptionWarning),
		Status:  metav1.ConditionTrue,
		Reason:  ReasonEtcdEncryptionUnknown,
		Message: "The operator cannot verify etcd encryption status. Ensure etcd encryption at rest is enabled in your Kubernetes cluster to protect Secrets (including unseal keys and root tokens) stored in etcd.",
	})

	unsafeAdmission := admissionStatus != nil && admissionStatus.UnsafeMode
	if unsafeAdmission {
		set(metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionSecurityRisk),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonUnsafeAdmissionDisabled,
			Message: "Unsafe admission mode is active; required admission guardrails are not enforced.",
		})
	} else if spec.Profile == openbaov1alpha1.ProfileDevelopment {
		set(metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionSecurityRisk),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonDevelopmentProfile,
			Message: "Cluster is using Development profile with relaxed security. Not suitable for production.",
		})
	} else if violation := hardenedcontract.EvaluateOpenBaoCluster(cluster); violation != nil {
		set(metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionSecurityRisk),
			Status:  metav1.ConditionTrue,
			Reason:  violation.Reason,
			Message: violation.Message,
		})
	} else {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, string(openbaov1alpha1.ConditionSecurityRisk))
	}

	admissionReady := admissionStatus == nil || admissionStatus.OverallReady
	admissionSummary := ""
	if admissionStatus != nil {
		admissionSummary = admissionStatus.SummaryMessage()
	}
	productionStatus, productionReason, productionMessage := evaluateProductionReady(cluster, admissionReady, admissionSummary, unsafeAdmission)
	set(metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionProductionReady),
		Status:  productionStatus,
		Reason:  productionReason,
		Message: productionMessage,
	})

	applyNodeSecurityCapabilityMismatchCondition(cluster, state, cluster.Generation, now)
}

// computePhase determines the cluster phase from state.
func computePhase(state *StatusState) openbaov1alpha1.ClusterPhase {
	if state.UpgradeFailed {
		return openbaov1alpha1.ClusterPhaseFailed
	}
	if state.UpgradeInProgress {
		return openbaov1alpha1.ClusterPhaseUpgrading
	}
	if state.BackupInProgress {
		return openbaov1alpha1.ClusterPhaseBackingUp
	}
	if state.Available {
		return openbaov1alpha1.ClusterPhaseRunning
	}
	return openbaov1alpha1.ClusterPhaseInitializing
}
