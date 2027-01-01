package statusops

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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
	set(buildAvailableCondition(state))
	set(voterTemplateCondition(cluster, state))
	set(buildDegradedCondition(spec, status))
	set(buildUpgradingCondition(status))
	set(buildBackupCondition(state.BackupInProgress, state.BackupJobName))
	set(buildUserAccessBootstrapCondition(spec.SelfInit))
	set(buildStorageConfiguredCondition(spec, state))
	set(state.voterClaims.readiness(openbaov1alpha1.ConditionVoterStorageReady, spec.Replicas))

	desired := portworkload.DesiredReaders(spec.ReadReplicas)
	set(buildReadReplicasReadyCondition(desired, state))
	set(state.readerTemplateCondition(cluster, desired))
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
	if desired > 0 {
		set(state.readerClaims.readiness(openbaov1alpha1.ConditionReadReplicaStorageReady, desired))
	} else {
		meta.RemoveStatusCondition(&status.Conditions, string(openbaov1alpha1.ConditionReadReplicaStorageReady))
	}

	set(metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionEtcdEncryptionWarning),
		Status:  metav1.ConditionTrue,
		Reason:  ReasonEtcdEncryptionUnknown,
		Message: "The operator cannot verify etcd encryption status. Ensure etcd encryption at rest is enabled in your Kubernetes cluster to protect Secrets (including unseal keys and root tokens) stored in etcd.",
	})

	violation := hardenedcontract.EvaluateSpec(spec)
	if admissionStatus != nil && admissionStatus.UnsafeMode {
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
	} else if violation != nil {
		set(metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionSecurityRisk),
			Status:  metav1.ConditionTrue,
			Reason:  violation.Reason,
			Message: violation.Message,
		})
	} else {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, string(openbaov1alpha1.ConditionSecurityRisk))
	}

	set(state.evaluateProductionReady(cluster, admissionStatus, violation))
	applyNodeSecurityCapabilityMismatchCondition(cluster, state, cluster.Generation, now)
}

// computePhase determines the cluster phase from state.
func computePhase(status *openbaov1alpha1.OpenBaoClusterStatus, state *StatusState) openbaov1alpha1.ClusterPhase {
	if phase := upgradePhase(status); phase != "" {
		return phase
	}
	if state.BackupInProgress {
		return openbaov1alpha1.ClusterPhaseBackingUp
	}
	if state.Available() {
		return openbaov1alpha1.ClusterPhaseRunning
	}
	return openbaov1alpha1.ClusterPhaseInitializing
}

func (s *StatusState) readerTemplateCondition(c *openbaov1alpha1.OpenBaoCluster, desired int32) metav1.Condition {
	condition := metav1.Condition{Type: string(openbaov1alpha1.ConditionReadReplicaTemplateCurrent), Status: metav1.ConditionUnknown, Reason: reasonUnknown, Message: "Waiting to confirm the read-replica publication"}
	switch {
	case desired == 0 && s.ReadReplicaReadinessKnown && !s.readersExpected(c):
		condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "ReadReplicasDisabled", "No read replicas remain"
	case s.readerTemplate == metav1.ConditionTrue:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "AllReadReplicasUpdated", "All read replicas use the current Pod template"
	case s.readerTemplate == metav1.ConditionFalse:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, ReasonRolloutInProgress, "Waiting for the read-replica pool to match the request"
	}
	return condition
}

func (s *StatusState) readersExpected(c *openbaov1alpha1.OpenBaoCluster) bool {
	return s.readerPool == readersPresent || portworkload.DesiredReaders(c.Spec.ReadReplicas) > 0 || portworkload.RollingInputsFor(c).ReadReplicas > 0
}
