package statusops

import (
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func determineStatusRequeue(
	logger logr.Logger,
	state *StatusState,
	original, cluster *openbaov1alpha1.OpenBaoCluster,
) recon.Result {
	if state == nil || original == nil || cluster == nil {
		return recon.Result{}
	}

	if state.StatefulSet != nil && !state.Available() {
		logger.V(1).Info("Waiting for all serving voters to report ready",
			"publishedReplicas", state.PublishedReplicas, "readyReplicas", state.ReadyReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if state.Available() && *state.ReadyReplicas != original.Status.ReadyReplicas {
		logger.V(1).Info("All serving voters became ready",
			"readyReplicas", *state.ReadyReplicas, "previousReadyReplicas", original.Status.ReadyReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	// Health does not watch Pods. Even if all voters are Ready now, the
	// next replacement can finish before the steady-state refresh.
	template := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionVoterTemplateCurrent))
	rolling := cluster.Status.Upgrade != nil || template != nil && template.Reason == ReasonRolloutInProgress
	if rolling && !state.UpgradeFailed {
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	return requeueReaders(logger, state, original.Status.ReadReplicas, portworkload.DesiredReaders(cluster.Spec.ReadReplicas))
}

func requeueReaders(
	logger logr.Logger, state *StatusState, previous *openbaov1alpha1.ReadReplicaStatus, desiredReadReplicas int32,
) recon.Result {
	if desiredReadReplicas <= 0 {
		return recon.Result{}
	}

	if state.ReadReplicaReadyReplicas != desiredReadReplicas {
		logger.V(1).Info("Read replica pool is still converging; requeuing to refresh status",
			"readReplicaReadyReplicas", state.ReadReplicaReadyReplicas,
			"desiredReadReplicas", desiredReadReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if !state.ReadServingKnown || !state.ReadServingAvailable {
		logger.V(1).Info("Read replica serving state has not fully converged; requeuing to refresh status",
			"readServingKnown", state.ReadServingKnown,
			"readServingAvailable", state.ReadServingAvailable,
			"desiredReadReplicas", desiredReadReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}
	if !state.ReadReplicaMembershipKnown || state.ReadReplicaRegisteredReplicas != desiredReadReplicas {
		logger.V(1).Info("Read replica raft membership has not fully converged; requeuing to refresh status",
			"readReplicaMembershipKnown", state.ReadReplicaMembershipKnown,
			"readReplicaRegisteredReplicas", state.ReadReplicaRegisteredReplicas,
			"desiredReadReplicas", desiredReadReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}
	if !state.ReadReplicaAutopilotKnown {
		logger.V(1).Info("Read replica Autopilot health has not been observed yet; requeuing to refresh status",
			"desiredReadReplicas", desiredReadReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if previous == nil {
		previous = &openbaov1alpha1.ReadReplicaStatus{}
	}
	if state.ReadReplicaReadyReplicas != previous.ReadyReplicas ||
		state.ReadReplicaRegisteredReplicas != previous.RegisteredReplicas ||
		state.ReadReplicaHealthyReplicas != previous.HealthyReplicas {
		logger.V(1).Info("Read replica status changed; requeuing once to ensure status is persisted",
			"readReplicaReadyReplicas", state.ReadReplicaReadyReplicas,
			"previousReadReplicaReadyReplicas", previous.ReadyReplicas,
			"readReplicaRegisteredReplicas", state.ReadReplicaRegisteredReplicas,
			"previousReadReplicaRegisteredReplicas", previous.RegisteredReplicas,
			"readReplicaHealthyReplicas", state.ReadReplicaHealthyReplicas,
			"previousReadReplicaHealthyReplicas", previous.HealthyReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	return recon.Result{}
}
