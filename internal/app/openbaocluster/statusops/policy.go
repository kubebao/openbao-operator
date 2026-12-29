package statusops

import (
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// PolicyInput contains the observed and persisted state used to compute the
// status fields owned by the status controller.
type PolicyInput struct {
	Original       *openbaov1alpha1.OpenBaoCluster
	Cluster        *openbaov1alpha1.OpenBaoCluster
	State          *StatusState
	AdmissionState *admission.Status
	Now            metav1.Time
}

// ApplyPolicy computes normal status fields and a requeue decision from observed state.
func ApplyPolicy(logger logr.Logger, input PolicyInput) recon.Result {
	applyAllConditions(input.Cluster, input.State, input.AdmissionState, input.Now)

	input.Cluster.Status.ReadyReplicas = input.State.ReadyReplicas
	input.Cluster.Status.ReadReplicas = buildReadReplicaStatus(input.Cluster, input.State)
	input.Cluster.Status.ActiveLeader = input.State.LeaderName
	input.Cluster.Status.Phase = computePhase(input.State)

	observedVersion := ObservedVersionFromPods(input.State)
	ReconcileCurrentVersion(logger, input.Cluster, input.State, observedVersion)

	return determineStatusRequeue(logger, input.State, input.Original, input.Cluster)
}

func buildReadReplicaStatus(
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) *openbaov1alpha1.ReadReplicaStatus {
	if cluster.Spec.ReadReplicas == nil {
		return nil
	}

	status := &openbaov1alpha1.ReadReplicaStatus{
		DesiredReplicas: cluster.Spec.ReadReplicas.Replicas,
	}

	status.Storage.DesiredPVCs = cluster.Spec.ReadReplicas.Replicas
	status.Storage.StorageClassName = portworkload.StorageClass(cluster, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
	if state != nil {
		status.ReadyReplicas = state.ReadReplicaReadyReplicas
		status.RegisteredReplicas = state.ReadReplicaRegisteredReplicas
		status.HealthyReplicas = state.ReadReplicaHealthyReplicas
		status.Storage.BoundPVCs = state.ReadReplicaBoundPVCs
		if len(state.ReadReplicaDataPVCStorageClassNames) == 1 {
			status.Storage.StorageClassName = state.ReadReplicaDataPVCStorageClassNames[0]
		}
	}
	return status
}
