package statusops

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// buildAvailableCondition builds the Available condition based on replica counts.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildAvailableCondition(state *StatusState) metav1.Condition {
	if state.ReadyReplicas == nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionAvailable),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Waiting for a consistent observation of the serving voter StatefulSet and its Pods",
		}
	}
	readyReplicas := *state.ReadyReplicas
	if state.Available() {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionAvailable),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonAllReplicasReady,
			Message: fmt.Sprintf("All %d replicas are ready", readyReplicas),
		}
	}

	if readyReplicas == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoReplicasReady,
			Message: "No replicas are ready yet",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionAvailable),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonNotReady,
		Message: fmt.Sprintf("Only %d/%d replicas are ready", readyReplicas, state.PublishedReplicas),
	}
}

// buildDegradedCondition builds the Degraded condition based on cluster state.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildDegradedCondition(
	spec *openbaov1alpha1.OpenBaoClusterSpec,
	status *openbaov1alpha1.OpenBaoClusterStatus,
	upgradeFailed bool,
) metav1.Condition {
	if status.BreakGlass != nil && status.BreakGlass.Active {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionDegraded),
			Status:  metav1.ConditionTrue,
			Reason:  reasonBreakGlassRequired,
			Message: buildBreakGlassConditionMessage(status.BreakGlass.Message),
		}
	}

	if upgradeFailed && status.Upgrade != nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionDegraded),
			Status:  metav1.ConditionTrue,
			Reason:  upgrade.UpgradeFailureReason(status.Upgrade),
			Message: buildRollingUpgradeFailedMessage(status.Upgrade),
		}
	}

	if status.Workload != nil && status.Workload.LastError != nil {
		return degraded(status.Workload.LastError)
	}
	if status.AdminOps != nil && status.AdminOps.LastError != nil {
		return degraded(status.AdminOps.LastError)
	}
	if spec.ReconcilePolicies && status.Workload != nil && status.Workload.PolicyReconciliation != nil {
		if last := status.Workload.PolicyReconciliation.LastError; last != nil {
			return degraded(last)
		}
	}

	selfInitEnabled := spec.SelfInit != nil && spec.SelfInit.Enabled
	if !selfInitEnabled {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionDegraded),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonRootTokenStored,
			Message: "SelfInit is disabled. The operator is storing the root token in a Secret, which violates Zero Trust principles. Anyone with Secret read access in this namespace can access the root token. Strongly consider enabling SelfInit (spec.selfInit.enabled=true) for production deployments.",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionDegraded),
		Status:  metav1.ConditionFalse,
		Reason:  reasonReconciling,
		Message: "No degradation has been recorded by the controller",
	}
}

func degraded(last *openbaov1alpha1.ControllerErrorStatus) metav1.Condition {
	return metav1.Condition{Type: string(openbaov1alpha1.ConditionDegraded), Status: metav1.ConditionTrue, Reason: last.Reason, Message: last.Message}
}

// buildBackupCondition builds the BackingUp condition based on backup job state.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildBackupCondition(backupInProgress bool, backupJobName string) metav1.Condition {
	if backupInProgress {
		message := "Backup in progress"
		if backupJobName != "" {
			message = fmt.Sprintf("Backup Job %s is running", backupJobName)
		}
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionBackingUp),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonInProgress,
			Message: message,
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionBackingUp),
		Status:  metav1.ConditionFalse,
		Reason:  reasonIdle,
		Message: "No backup is currently in progress",
	}
}

// buildReadReplicasReadyCondition reports whether the read-replica pool has the
// desired number of Ready Pods.
func buildReadReplicasReadyCondition(desired int32, state *StatusState) metav1.Condition {
	if desired == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasReady),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoReadReplicasConfigured,
			Message: "No steady-state read replicas are configured",
		}
	}

	if state == nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasReady),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Read-replica readiness has not been observed yet",
		}
	}

	if state.ReadReplicaReadyReplicas == desired {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasReady),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonAllReadReplicasReady,
			Message: fmt.Sprintf("All %d read replicas are ready", desired),
		}
	}

	if state.ReadReplicaReadyReplicas == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasReady),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoReadyReadReplicas,
			Message: "No read replicas are ready yet",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionReadReplicasReady),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonReadReplicasNotReady,
		Message: fmt.Sprintf("Only %d/%d read replicas are ready", state.ReadReplicaReadyReplicas, desired),
	}
}

// buildReadServingAvailableCondition reports whether at least one read-replica
// Pod is observed in a read-serving state.
func buildReadServingAvailableCondition(desired int32, state *StatusState) metav1.Condition {
	if desired == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoReadReplicasConfigured,
			Message: "No steady-state read replicas are configured",
		}
	}

	if state == nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Read-serving availability has not been observed yet",
		}
	}

	if state.ReadReplicaReadyReplicas == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonNoReadyReadReplicas,
			Message: "No ready read replicas are available to serve reads",
		}
	}

	if !state.ReadServingKnown {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Read-serving availability has not been observed yet",
		}
	}

	if state.ReadServingAvailable {
		reason := ReasonReadServingAvailable
		message := "At least one read replica is serving reads"
		if state.ReadyReplicas != nil && !state.Available() {
			reason = ReasonReadServingWithoutQuorum
			message = "At least one read replica is serving reads even though the voter pool is not fully available"
		}
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: message,
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionReadServingAvailable),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonPodsNotServingReads,
		Message: "Read replicas are ready but none are currently observed in a read-serving state",
	}
}

// buildRaftMembershipReadyCondition reports whether observed non-voter
// membership matches the declared read-replica pool size.
func buildRaftMembershipReadyCondition(desired int32, state *StatusState) metav1.Condition {
	if desired == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionRaftMembershipReady),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonNoReadReplicasConfigured,
			Message: "No steady-state read replicas are configured, so no non-voter membership is expected",
		}
	}

	if state == nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionRaftMembershipReady),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Raft membership has not been observed yet",
		}
	}

	if state.ReadReplicaRegisteredReplicas == desired {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionRaftMembershipReady),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonRaftMembershipReady,
			Message: fmt.Sprintf("Observed %d/%d read replicas registered in Raft membership", desired, desired),
		}
	}

	if !state.ReadReplicaMembershipKnown {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionRaftMembershipReady),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Raft membership has not been observed yet",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionRaftMembershipReady),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonReadReplicasNotReady,
		Message: fmt.Sprintf("Observed %d/%d read replicas registered in Raft membership", state.ReadReplicaRegisteredReplicas, desired),
	}
}

// buildReadReplicasAutopilotHealthyCondition reports whether the observed
// read-replica peers are healthy according to the Raft Autopilot state endpoint.
func buildReadReplicasAutopilotHealthyCondition(desired int32, state *StatusState) metav1.Condition {
	if desired == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonNoReadReplicasConfigured,
			Message: "No steady-state read replicas are configured, so no read-replica Autopilot health is expected",
		}
	}

	if state == nil {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Read-replica Autopilot health has not been observed yet",
		}
	}

	if !state.ReadReplicaAutopilotKnown {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Read-replica Autopilot health has not been observed yet",
		}
	}

	if state.ReadReplicaHealthyReplicas == desired {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonReadReplicasAutopilotHealthy,
			Message: fmt.Sprintf("All %d read replicas are healthy according to Raft Autopilot", desired),
		}
	}

	if state.ReadReplicaHealthyReplicas == 0 {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonReadReplicasAutopilotUnhealthy,
			Message: "No read replicas are healthy according to Raft Autopilot",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionReadReplicasAutopilotHealthy),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonReadReplicasAutopilotUnhealthy,
		Message: fmt.Sprintf("Only %d/%d read replicas are healthy according to Raft Autopilot", state.ReadReplicaHealthyReplicas, desired),
	}
}

func (inv claimInventory) readiness(kind openbaov1alpha1.ConditionType, desired int32) metav1.Condition {
	c := metav1.Condition{Type: string(kind), Status: metav1.ConditionUnknown, Reason: reasonUnknown, Message: "Waiting for a valid storage request and an observation of its data volumes"}
	if inv.ready == nil || desired < 1 {
		return c
	}
	c.Message = fmt.Sprintf("%d of %d requested data volumes are bound at the requested size with no pending expansion", *inv.ready, desired)
	c.Status, c.Reason = metav1.ConditionFalse, "DataVolumesPending"
	if *inv.ready == desired {
		c.Status, c.Reason = metav1.ConditionTrue, "DataVolumesReady"
	}
	return c
}

func buildStorageConfiguredCondition(spec *openbaov1alpha1.OpenBaoClusterSpec, state *StatusState) metav1.Condition {
	const kind = openbaov1alpha1.ConditionStorageConfigured
	if state == nil {
		return storageNotObserved(kind)
	}
	desired, field := portworkload.StorageClass(spec, constants.LabelValueOpenBaoWorkloadPoolVoter)
	return storageClassCondition(kind, desired, field, state.voterClaims.count, state.voterClaims.classes, state.voterClaims.unset)
}

func buildReadReplicaStorageConfiguredCondition(spec *openbaov1alpha1.OpenBaoClusterSpec, state *StatusState) metav1.Condition {
	const kind = openbaov1alpha1.ConditionReadReplicaStorageConfigured
	if portworkload.DesiredReaders(spec.ReadReplicas) == 0 {
		return metav1.Condition{Type: string(kind), Status: metav1.ConditionFalse, Reason: ReasonNoReadReplicasConfigured,
			Message: "No steady-state read replicas are configured"}
	}
	if state == nil {
		return storageNotObserved(kind)
	}
	desired, field := portworkload.StorageClass(spec, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
	return storageClassCondition(kind, desired, field, state.readerClaims.count, state.readerClaims.classes, state.readerClaims.unset)
}

func storageNotObserved(kind openbaov1alpha1.ConditionType) metav1.Condition {
	message := "Storage configuration has not been observed yet"
	if kind == openbaov1alpha1.ConditionReadReplicaStorageConfigured {
		message = "Read-replica storage configuration has not been observed yet"
	}
	return metav1.Condition{Type: string(kind), Status: metav1.ConditionUnknown, Reason: reasonUnknown, Message: message}
}

// Both pools use the same rules once reader inheritance has been resolved.
// An unset class on existing claims differs from an omitted request before creation.
func storageClassCondition(kind openbaov1alpha1.ConditionType, desired, field string, count int, classes []string, unset bool) metav1.Condition {
	pool := "data"
	owner, all := "cluster", "OpenBao data PVCs"
	if kind == openbaov1alpha1.ConditionReadReplicaStorageConfigured {
		pool = "read-replica data"
		owner, all = "read pool", "read-replica data PVCs"
	}
	result := func(value metav1.ConditionStatus, reason, message string) metav1.Condition {
		return metav1.Condition{Type: string(kind), Status: value, Reason: reason, Message: message}
	}
	switch {
	case count == 0 && desired != "":
		return result(metav1.ConditionTrue, ReasonStorageClassConfigured, fmt.Sprintf(
			"Configured to request StorageClass %q when %s PVCs are created. This choice becomes effectively immutable after PVC creation.", desired, pool))
	case count == 0:
		return result(metav1.ConditionUnknown, ReasonStorageClassPending, fmt.Sprintf(
			"No %s PVCs are present yet and %s is unset. The %s will rely on the default StorageClass when PVCs are created; set it explicitly on new clusters if you need a specific class.",
			pool, field, owner))
	case len(classes) == 0 && !unset:
		return storageNotObserved(kind)
	case len(classes) == 0 && desired != "":
		return result(metav1.ConditionFalse, ReasonStorageClassMismatch, fmt.Sprintf(
			"%s=%q does not match the observed %s PVCs, which were created without a StorageClass. Storage class selection is effectively immutable after PVC creation.", field, desired, pool))
	case len(classes) == 0:
		return result(metav1.ConditionTrue, ReasonStorageClassUnset, fmt.Sprintf(
			"All %d %s PVCs were created without a StorageClass. Set %s explicitly on new clusters if you need a specific class; the effective storage path is immutable after PVC creation.", count, pool, field))
	case unset || len(classes) > 1:
		observed := append([]string{}, classes...)
		if unset {
			observed = append(observed, "<unset>")
		}
		sort.Strings(observed)
		return result(metav1.ConditionFalse, ReasonStorageClassInconsistent, fmt.Sprintf(
			"Observed inconsistent StorageClass values across %d %s PVCs: %s. All %s should use one effective storage class.", count, pool, strings.Join(observed, ", "), all))
	case desired == "":
		return result(metav1.ConditionTrue, ReasonStorageClassDefaulted, fmt.Sprintf(
			"Using default StorageClass %q on %d %s PVCs. Set %s explicitly on new clusters if you need a specific class; this choice is effectively immutable after PVC creation.", classes[0], count, pool, field))
	case desired != classes[0]:
		return result(metav1.ConditionFalse, ReasonStorageClassMismatch, fmt.Sprintf(
			"%s=%q does not match the observed %s PVC StorageClass %q. Storage class selection is effectively immutable after PVC creation.", field, desired, pool, classes[0]))
	default:
		return result(metav1.ConditionTrue, ReasonStorageClassConfigured, fmt.Sprintf(
			"Using configured StorageClass %q on %d %s PVCs. This choice is effectively immutable after PVC creation.", classes[0], count, pool))
	}
}

// buildInitializedCondition builds the OpenBaoInitialized condition from pod labels.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildInitializedCondition(initialized, present bool) metav1.Condition {
	if !present {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoInitialized),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "OpenBao initialization state is not yet available via service registration",
		}
	}

	if initialized {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoInitialized),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonInitialized,
			Message: "OpenBao reports initialized",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionOpenBaoInitialized),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonNotInitialized,
		Message: "OpenBao reports not initialized",
	}
}

// buildSealedCondition builds the OpenBaoSealed condition from pod labels.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildSealedCondition(sealed, present bool) metav1.Condition {
	if !present {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoSealed),
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "OpenBao seal state is not yet available via service registration",
		}
	}

	if sealed {
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoSealed),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonSealed,
			Message: "OpenBao reports sealed",
		}
	}

	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionOpenBaoSealed),
		Status:  metav1.ConditionFalse,
		Reason:  ReasonUnsealed,
		Message: "OpenBao reports unsealed",
	}
}

// buildLeaderCondition builds the OpenBaoLeader condition from leader count.
// ObservedGeneration and LastTransitionTime must be set by the caller.
func buildLeaderCondition(leaderCount int, leaderName string) metav1.Condition {
	switch leaderCount {
	case 0:
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoLeader),
			Status:  metav1.ConditionUnknown,
			Reason:  ReasonLeaderUnknown,
			Message: "No active leader label observed on pods",
		}
	case 1:
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoLeader),
			Status:  metav1.ConditionTrue,
			Reason:  ReasonLeaderFound,
			Message: fmt.Sprintf("Leader is %s", leaderName),
		}
	default:
		return metav1.Condition{
			Type:    string(openbaov1alpha1.ConditionOpenBaoLeader),
			Status:  metav1.ConditionFalse,
			Reason:  ReasonMultipleLeaders,
			Message: fmt.Sprintf("Multiple leaders detected via pod labels (%d)", leaderCount),
		}
	}
}

func applyNodeSecurityCapabilityMismatchCondition(cluster *openbaov1alpha1.OpenBaoCluster, state *StatusState, gen int64, now metav1.Time) {
	appArmorEnabled := cluster.Spec.WorkloadHardening != nil && cluster.Spec.WorkloadHardening.AppArmorEnabled
	if !appArmorEnabled {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, string(openbaov1alpha1.ConditionNodeSecurityCapabilityMismatch))
		return
	}

	cond := metav1.Condition{
		Type:               string(openbaov1alpha1.ConditionNodeSecurityCapabilityMismatch),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             reasonReady,
		Message:            "No node security capability mismatch detected for enabled workload hardening settings",
	}

	if state != nil && state.StatefulSet != nil {
		for _, ssCond := range state.StatefulSet.Status.Conditions {
			if ssCond.Type != "ReplicaFailure" {
				continue
			}
			msg := strings.ToLower(ssCond.Message)
			if strings.Contains(msg, "apparmor") {
				cond.Status = metav1.ConditionTrue
				cond.Reason = ReasonAppArmorUnsupported
				cond.Message = "AppArmor is enabled (spec.workloadHardening.appArmorEnabled=true) but the workload cannot be admitted/scheduled due to AppArmor support mismatch: " + ssCond.Message
				break
			}
		}
	}

	meta.SetStatusCondition(&cluster.Status.Conditions, cond)
}
