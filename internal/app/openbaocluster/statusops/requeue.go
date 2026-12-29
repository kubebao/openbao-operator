package statusops

import (
	"github.com/go-logr/logr"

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

	previousReadyReplicas := original.Status.ReadyReplicas
	readyReplicasChanged := state.ReadyReplicas != previousReadyReplicas
	desiredReadReplicas := portworkload.DesiredReaders(cluster.Spec.ReadReplicas)
	previousReadReadyReplicas := int32(0)
	previousReadRegisteredReplicas := int32(0)
	previousReadHealthyReplicas := int32(0)
	if original.Status.ReadReplicas != nil {
		previousReadReadyReplicas = original.Status.ReadReplicas.ReadyReplicas
		previousReadRegisteredReplicas = original.Status.ReadReplicas.RegisteredReplicas
		previousReadHealthyReplicas = original.Status.ReadReplicas.HealthyReplicas
	}
	readReadyReplicasChanged := state.ReadReplicaReadyReplicas != previousReadReadyReplicas
	readRegisteredReplicasChanged := state.ReadReplicaRegisteredReplicas != previousReadRegisteredReplicas
	readHealthyReplicasChanged := state.ReadReplicaHealthyReplicas != previousReadHealthyReplicas

	if state.StatusStale {
		logger.V(1).Info("StatefulSet status may be stale; requeuing to check status")
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if !state.Available && state.ReadyReplicas > 0 {
		logger.V(1).Info("Not all replicas are ready; requeuing to check status",
			"readyReplicas", state.ReadyReplicas,
			"desiredReplicas", cluster.Spec.Replicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if state.Available && readyReplicasChanged {
		logger.V(1).Info("All replicas became ready; requeuing once to ensure status is persisted",
			"readyReplicas", state.ReadyReplicas,
			"previousReadyReplicas", previousReadyReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if desiredReadReplicas > 0 && state.ReadReplicaReadyReplicas != desiredReadReplicas {
		logger.V(1).Info("Read replica pool is still converging; requeuing to refresh status",
			"readReplicaReadyReplicas", state.ReadReplicaReadyReplicas,
			"desiredReadReplicas", desiredReadReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	if desiredReadReplicas > 0 && state.ReadReplicaReadyReplicas == desiredReadReplicas {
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
	}

	if desiredReadReplicas > 0 && (readReadyReplicasChanged || readRegisteredReplicasChanged || readHealthyReplicasChanged) {
		logger.V(1).Info("Read replica status changed; requeuing once to ensure status is persisted",
			"readReplicaReadyReplicas", state.ReadReplicaReadyReplicas,
			"previousReadReplicaReadyReplicas", previousReadReadyReplicas,
			"readReplicaRegisteredReplicas", state.ReadReplicaRegisteredReplicas,
			"previousReadReplicaRegisteredReplicas", previousReadRegisteredReplicas,
			"readReplicaHealthyReplicas", state.ReadReplicaHealthyReplicas,
			"previousReadReplicaHealthyReplicas", previousReadHealthyReplicas)
		return recon.Result{RequeueAfter: constants.RequeueShort}
	}

	return recon.Result{}
}
