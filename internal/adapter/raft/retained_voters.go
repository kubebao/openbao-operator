package raft

import (
	"fmt"
	"strconv"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// checkRetainedVoters confirms that the voters are exactly the first retained
// Pods of the StatefulSet. Other members must be read replicas. An address
// identifies the Pod because a node ID can have any name.
func checkRetainedVoters(
	cluster *openbaov1alpha1.OpenBaoCluster, config *portopenbao.RaftConfigurationResponse, statefulSetName string, retained int32,
) error {
	if config == nil {
		return fmt.Errorf("no Raft membership was returned")
	}
	service := "." + resourceidentity.HeadlessServiceName(cluster) + "." + cluster.Namespace + ".svc"
	readPool := resourceidentity.ReadReplicaStatefulSetName(cluster)
	ids, pods := map[string]bool{}, map[string]bool{}
	voters := int32(0)
	for _, server := range config.Config.Servers {
		host, err := portopenbao.RaftMemberHost(server.Address)
		if err != nil {
			return fmt.Errorf("member %q: %w", server.NodeID, err)
		}
		pod, local := strings.CutSuffix(host, service)
		if !local || server.NodeID == "" || ids[server.NodeID] || pods[pod] {
			return fmt.Errorf("member %q at %s has an ambiguous identity", server.NodeID, host)
		}
		ids[server.NodeID], pods[pod] = true, true
		if server.NodeID != pod && (podOrdinal(server.NodeID, statefulSetName) >= 0 || podOrdinal(server.NodeID, readPool) >= 0) {
			return fmt.Errorf("member %q has the address of Pod %s", server.NodeID, pod)
		}
		ordinal := podOrdinal(pod, statefulSetName)
		expected := ordinal >= 0 && ordinal < retained
		if server.Voter != expected || (!expected && podOrdinal(pod, readPool) < 0) {
			return fmt.Errorf("member %q at Pod %s has an unexpected role", server.NodeID, pod)
		}
		if expected {
			voters++
		}
	}
	if voters != retained {
		return fmt.Errorf("found %d of %d expected voters", voters, retained)
	}
	return nil
}

// podOrdinal returns -1 if the name is not a Pod of the StatefulSet.
func podOrdinal(name, statefulSetName string) int32 {
	suffix, ok := strings.CutPrefix(name, statefulSetName+"-")
	ordinal, err := strconv.ParseInt(suffix, 10, 32)
	if !ok || err != nil || strconv.FormatInt(ordinal, 10) != suffix {
		return -1
	}
	return int32(ordinal)
}
