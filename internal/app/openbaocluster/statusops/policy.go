package statusops

import (
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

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
	observeActiveVoters(input.Cluster, input.State)
	applyAllConditions(input.Cluster, input.State, input.AdmissionState, input.Now)

	input.Cluster.Status.ReadyReplicas = ptr.Deref(input.State.ReadyReplicas, 0)
	input.Cluster.Status.ReadReplicas = buildReadReplicaStatus(&input.Cluster.Spec, input.State)
	input.Cluster.Status.ActiveLeader = input.State.LeaderName
	input.Cluster.Status.Phase = computePhase(input.State)

	return determineStatusRequeue(logger, input.State, input.Original, input.Cluster)
}

func buildReadReplicaStatus(
	spec *openbaov1alpha1.OpenBaoClusterSpec,
	state *StatusState,
) *openbaov1alpha1.ReadReplicaStatus {
	if spec.ReadReplicas == nil {
		return nil
	}

	status := &openbaov1alpha1.ReadReplicaStatus{
		DesiredReplicas: spec.ReadReplicas.Replicas,
	}

	status.Storage.DesiredPVCs = spec.ReadReplicas.Replicas
	status.Storage.StorageClassName = portworkload.StorageClass(spec, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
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
