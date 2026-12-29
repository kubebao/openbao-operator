package openbaocluster

import (
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Restart ordering uses the replica counts selected for this pass. Readers
// restart before voters even though new peer removals follow the opposite order.
func applyReadFirstRestartOrdering(cluster *openbaov1alpha1.OpenBaoCluster, voters, reads *guardedStatefulSet) bool {
	desiredRestartAt := portworkload.RequestedRestartAt(cluster)
	if desiredRestartAt == "" {
		return false
	}

	voters.spec.RestartAt = stringPtr(desiredRestartAt)
	reads.spec.RestartAt = stringPtr(desiredRestartAt)
	if !cluster.Status.Initialized || voters.sts == nil || cluster.Spec.ReadReplicas == nil ||
		reads.spec.SkipReconciliation || reads.spec.Replicas == 0 {
		return false
	}
	if statefulSetRestartAtSettled(reads.sts, desiredRestartAt, reads.spec.Replicas) {
		return false
	}

	currentVoterRestartAt := portworkload.PublishedRestartAt(voters.sts)
	voters.spec.RestartAt = stringPtr(currentVoterRestartAt)
	return currentVoterRestartAt != desiredRestartAt
}

func statefulSetRestartAtSettled(sts *appsv1.StatefulSet, desiredRestartAt string, replicas int32) bool {
	if sts == nil {
		return false
	}
	if portworkload.PublishedRestartAt(sts) != strings.TrimSpace(desiredRestartAt) {
		return false
	}
	if sts.Status.ObservedGeneration < sts.Generation {
		return false
	}
	if sts.Status.ReadyReplicas != replicas {
		return false
	}
	if sts.Status.UpdatedReplicas != replicas {
		return false
	}
	if sts.Status.CurrentReplicas != replicas {
		return false
	}
	if sts.Status.CurrentRevision != "" && sts.Status.UpdateRevision != "" && sts.Status.CurrentRevision != sts.Status.UpdateRevision {
		return false
	}
	return true
}

func stringPtr(value string) *string {
	return &value
}
