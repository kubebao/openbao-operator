package cluster

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ComputeRequiredDNSSANs returns the additional server certificate names for
// read replicas and revisioned voter pools, including a retained serving pool.
func ComputeRequiredDNSSANs(cluster *openbaov1alpha1.OpenBaoCluster) []string {
	if cluster == nil || cluster.Namespace == "" || cluster.Name == "" {
		return nil
	}

	var dnsNames []string
	headless := resourceidentity.HeadlessServiceName(cluster)
	addPodNames := func(setName string, replicas int32) {
		for ordinal := range replicas {
			name := fmt.Sprintf("%s-%d.%s.%s.svc", setName, ordinal, headless, cluster.Namespace)
			dnsNames = append(dnsNames, name, name+".cluster.local")
		}
	}
	addPodNames(resourceidentity.ReadReplicaStatefulSetName(cluster), portworkload.RollingInputsFor(cluster).ReadReplicas)
	if readReplicaServiceEnabled(cluster) {
		name := fmt.Sprintf("%s.%s.svc", resourceidentity.ReadReplicaServiceName(cluster), cluster.Namespace)
		dnsNames = append(dnsNames, name, name+".cluster.local")
	}

	if portworkload.StableVoterRevision(cluster) != "" {
		addPodNames(portworkload.StableVoterStatefulSetName(cluster), max(cluster.Spec.Replicas, portworkload.RollingVoters(cluster, nil)))
	}
	return dnsNames
}

func readReplicaServiceEnabled(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Spec.ReadReplicas != nil &&
		cluster.Spec.ReadReplicas.Replicas > 0 &&
		cluster.Spec.ReadReplicas.Service != nil &&
		cluster.Spec.ReadReplicas.Service.Enabled
}
