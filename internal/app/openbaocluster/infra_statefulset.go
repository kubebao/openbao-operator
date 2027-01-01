package openbaocluster

import (
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// computeStatefulSetSpec computes the StatefulSetSpec from the cluster and verified image digests.
func (r *infraReconciler) computeStatefulSetSpec(
	cluster *openbaov1alpha1.OpenBaoCluster,
	verifiedImageDigest string,
	verifiedInitContainerDigest string,
) workloadsvc.StatefulSetSpec {
	revision := portworkload.StableVoterRevision(cluster)
	return workloadsvc.StatefulSetSpec{
		Name:               resourceidentity.VoterStatefulSetName(cluster, revision),
		Revision:           revision,
		Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           portworkload.RollingInputsFor(cluster).Replicas,
	}
}

func (r *infraReconciler) computeReadReplicaStatefulSetSpec(
	cluster *openbaov1alpha1.OpenBaoCluster,
	verifiedImageDigest string,
	verifiedInitContainerDigest string,
) workloadsvc.StatefulSetSpec {
	readers := portworkload.RollingInputsFor(cluster).ReadReplicas
	return workloadsvc.StatefulSetSpec{
		Name:               resourceidentity.ReadReplicaStatefulSetName(cluster),
		Pool:               constants.LabelValueOpenBaoWorkloadPoolReadReplica,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           readers,
		DisableSelfInit:    true,
		SkipReconciliation: readers == 0 && cluster.Spec.ReadReplicas == nil,
	}
}
