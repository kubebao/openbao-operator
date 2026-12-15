package workload

import (
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func usesStaticSeal(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if cluster.Spec.Unseal == nil {
		return true
	}
	if cluster.Spec.Unseal.Type == "" {
		return true
	}
	return cluster.Spec.Unseal.Type == portopenbao.SealTypeStatic
}

func statefulSetNameForSpec(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) string {
	if spec.Name != "" {
		return spec.Name
	}
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return resourceidentity.ReadReplicaStatefulSetName(cluster)
	}
	return resourceidentity.VoterStatefulSetName(cluster, spec.Revision)
}

func configMapNameForSpec(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) string {
	return resourceidentity.ConfigMapNameForPoolWithRevision(cluster, spec.Pool, spec.Revision)
}

func int32Ptr(v int32) *int32 {
	return &v
}
