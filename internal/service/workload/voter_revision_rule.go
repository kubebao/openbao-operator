package workload

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// A replacement after a frozen promotion requires currentRevision on every
// voter. Other actions require updateRevision from firstUpdated onward.
// Setting firstUpdated to the replica count permits mixed revisions.
type voterRevisionRule struct {
	retainCurrent bool
	firstUpdated  int64
}

func observedVoterRevision(sts *appsv1.StatefulSet) bool {
	return sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 && sts.Status.ObservedGeneration >= sts.Generation && sts.Status.UpdateRevision != ""
}

// Choose the rule from each StatefulSet snapshot, including the one read
// after the Raft checks. A retry checkpoint can change between the two reads.
func (action voterDisruption) revisionRule(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (voterRevisionRule, error) {
	if !observedVoterRevision(sts) {
		return voterRevisionRule{}, fmt.Errorf("voter StatefulSet has not observed the desired voter template")
	}
	template := readVoterTemplate(sts)
	ordered := template.repair == "" && !template.blueGreenOnDelete(cluster)
	if action.retryPod != nil {
		if sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType ||
			template.retry != voterRetryHoldValue ||
			sts.Annotations[constants.AnnotationVoterRetryReset] == "" {
			return voterRevisionRule{}, fmt.Errorf("waiting for the voter retry hold and checkpoint")
		}
		// An unavailable original voter can be repaired before higher ordinals.
		ordered = portworkload.PodReady(action.retryPod)
	}
	if action.target == "" {
		return voterRevisionRule{firstUpdated: 0}, nil
	}
	ordinal, ok := resourceidentity.StatefulSetPodOrdinal(sts.Name, action.target)
	if !ok || ordinal >= int64(*sts.Spec.Replicas) {
		return voterRevisionRule{}, fmt.Errorf("target %s is outside the voter StatefulSet", action.target)
	}
	if action.replacing && template.retainsCurrentRevision(cluster) {
		return voterRevisionRule{retainCurrent: true}, nil
	}
	if !ordered {
		return voterRevisionRule{firstUpdated: int64(*sts.Spec.Replicas)}, nil
	}
	if !action.replacing && action.targetUID != "" {
		return voterRevisionRule{firstUpdated: ordinal}, nil
	}
	return voterRevisionRule{firstUpdated: ordinal + 1}, nil
}

func (rule voterRevisionRule) check(sts *appsv1.StatefulSet, ordinal int32, name, revision string) error {
	switch {
	case rule.retainCurrent:
		if revision != sts.Status.CurrentRevision {
			return fmt.Errorf("waiting for the retained revision on voter Pod %s", name)
		}
	case rule.requiresUpdate(ordinal) && revision != sts.Status.UpdateRevision:
		return fmt.Errorf("waiting for the updated revision on voter Pod %s", name)
	}
	return nil
}

func (rule voterRevisionRule) requiresUpdate(ordinal int32) bool {
	return !rule.retainCurrent && int64(ordinal) >= rule.firstUpdated
}
