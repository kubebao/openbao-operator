package statusops

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
)

// applyAllConditions computes and sets all status conditions from cluster state.
// This consolidates condition logic to eliminate duplicate code paths.
func applyAllConditions(
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
	admissionStatus *admission.Status,
	now metav1.Time,
) {
	gen := cluster.Generation
	applyPolicyReconciliationCondition(cluster, now, "")

	initCond := buildInitializedCondition(state.Initialized, state.InitializedKnown)
	initCond.ObservedGeneration = gen
	initCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, initCond)

	sealedCond := buildSealedCondition(state.Sealed, state.SealedKnown)
	sealedCond.ObservedGeneration = gen
	sealedCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, sealedCond)

	leaderCond := buildLeaderCondition(state.LeaderCount, state.LeaderName)
	leaderCond.ObservedGeneration = gen
	leaderCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, leaderCond)

	availableCond := buildAvailableCondition(cluster, state.ReadyReplicas)
	availableCond.ObservedGeneration = gen
	availableCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, availableCond)

	templateCond := voterTemplateCondition(cluster.Status.Voters, cluster.Spec.Replicas)
	templateCond.ObservedGeneration = gen
	templateCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, templateCond)

	degradedCond := buildDegradedCondition(cluster, state.UpgradeFailed)
	degradedCond.ObservedGeneration = gen
	degradedCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, degradedCond)

	upgradingCond := buildUpgradingCondition(cluster)
	upgradingCond.ObservedGeneration = gen
	upgradingCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, upgradingCond)

	backupCond := buildBackupCondition(state.BackupInProgress, state.BackupJobName)
	backupCond.ObservedGeneration = gen
	backupCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, backupCond)

	userAccessCond := buildUserAccessBootstrapCondition(cluster)
	userAccessCond.ObservedGeneration = gen
	userAccessCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, userAccessCond)

	storageCond := buildStorageConfiguredCondition(cluster, state)
	storageCond.ObservedGeneration = gen
	storageCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, storageCond)

	readReadyCond := buildReadReplicasReadyCondition(cluster, state)
	readReadyCond.ObservedGeneration = gen
	readReadyCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, readReadyCond)

	readServingCond := buildReadServingAvailableCondition(cluster, state)
	readServingCond.ObservedGeneration = gen
	readServingCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, readServingCond)

	raftMembershipCond := buildRaftMembershipReadyCondition(cluster, state)
	raftMembershipCond.ObservedGeneration = gen
	raftMembershipCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, raftMembershipCond)
	if desiredReadReplicaCount(cluster) > 0 {
		registration := raftMembershipCond
		registration.Type = string(openbaov1alpha1.ConditionReadReplicasRegistered)
		meta.SetStatusCondition(&cluster.Status.Conditions, registration)
	} else {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, string(openbaov1alpha1.ConditionReadReplicasRegistered))
	}

	autopilotHealthCond := buildReadReplicasAutopilotHealthyCondition(cluster, state)
	autopilotHealthCond.ObservedGeneration = gen
	autopilotHealthCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, autopilotHealthCond)

	readStorageCond := buildReadReplicaStorageConfiguredCondition(cluster, state)
	readStorageCond.ObservedGeneration = gen
	readStorageCond.LastTransitionTime = now
	meta.SetStatusCondition(&cluster.Status.Conditions, readStorageCond)

	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               string(openbaov1alpha1.ConditionEtcdEncryptionWarning),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             ReasonEtcdEncryptionUnknown,
		Message:            "The operator cannot verify etcd encryption status. Ensure etcd encryption at rest is enabled in your Kubernetes cluster to protect Secrets (including unseal keys and root tokens) stored in etcd.",
	})

	unsafeAdmission := admissionStatus != nil && admissionStatus.UnsafeMode
	if unsafeAdmission {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               string(openbaov1alpha1.ConditionSecurityRisk),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			LastTransitionTime: now,
			Reason:             ReasonUnsafeAdmissionDisabled,
			Message:            "Unsafe admission mode is active; required admission guardrails are not enforced.",
		})
	} else if cluster.Spec.Profile == openbaov1alpha1.ProfileDevelopment {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               string(openbaov1alpha1.ConditionSecurityRisk),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			LastTransitionTime: now,
			Reason:             ReasonDevelopmentProfile,
			Message:            "Cluster is using Development profile with relaxed security. Not suitable for production.",
		})
	} else if violation := hardenedcontract.EvaluateOpenBaoCluster(cluster); violation != nil {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               string(openbaov1alpha1.ConditionSecurityRisk),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			LastTransitionTime: now,
			Reason:             violation.Reason,
			Message:            violation.Message,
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
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               string(openbaov1alpha1.ConditionProductionReady),
		Status:             productionStatus,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             productionReason,
		Message:            productionMessage,
	})

	applyNodeSecurityCapabilityMismatchCondition(cluster, state, gen, now)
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
