package openbaocluster

import (
	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// computeStatefulSetSpec computes the StatefulSetSpec from the cluster and verified image digests.
func (r *infraReconciler) computeStatefulSetSpec(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	verifiedImageDigest string,
	verifiedInitContainerDigest string,
) workloadsvc.StatefulSetSpec {
	voters := portworkload.ResolveVoterTopology(cluster)
	spec := workloadsvc.StatefulSetSpec{
		Name:               resourceidentity.VoterStatefulSetName(cluster, voters.BlueRevision),
		Revision:           voters.BlueRevision,
		Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           cluster.Spec.Replicas,
		DisableSelfInit:    false,
		SkipReconciliation: false,
	}

	bg := cluster.Status.BlueGreen
	if !voters.BlueGreen || bg == nil || bg.Phase == openbaov1alpha1.PhaseIdle {
		return spec
	}

	spec.Replicas = upgrade.BlueGreenSourceReplicas(cluster)
	spec.SkipReconciliation = bg.BlueReplicas == 0
	if bg.Phase == openbaov1alpha1.PhaseDemotingBlue || bg.Phase == openbaov1alpha1.PhaseCleanup {
		logger.Info("Skipping Blue StatefulSet reconciliation during cleanup phase",
			"phase", bg.Phase,
			"blueRevision", bg.BlueRevision)
		spec.SkipReconciliation = true
	}

	return spec
}

func (r *infraReconciler) computeReadReplicaStatefulSetSpec(
	cluster *openbaov1alpha1.OpenBaoCluster,
	verifiedImageDigest string,
	verifiedInitContainerDigest string,
) workloadsvc.StatefulSetSpec {
	replicas := int32(0)
	if cluster.Spec.ReadReplicas != nil {
		replicas = cluster.Spec.ReadReplicas.Replicas
	}

	return workloadsvc.StatefulSetSpec{
		Name:               resourceidentity.ReadReplicaStatefulSetName(cluster),
		Pool:               constants.LabelValueOpenBaoWorkloadPoolReadReplica,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           replicas,
		DisableSelfInit:    true,
		SkipReconciliation: cluster.Spec.ReadReplicas == nil,
	}
}
