package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Before the voter template changes, reconcileReaders can publish readers
// or record the UID of the pool created by this attempt.
func (m *Manager) reconcileReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) error {
	in := portworkload.Transition(c)
	if in.ReadReplicas == 0 {
		return nil
	}
	sts, actual, err := m.readReaderPublication(ctx, c)
	if err != nil {
		return err
	}
	if actual == in.ReaderTarget {
		if in.ReaderUID == "" && sts.UID != "" && sts.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID {
			in.ReaderUID = string(sts.UID)
			return portworkload.ErrVoterRolloutWaiting
		}
		return m.verifyReaders(ctx, logger, c, sts)
	}
	if string(sts.UID) != in.ReaderUID || actual != in.ReaderSource || m.candidate.PublishReaders == nil {
		return portworkload.ErrVoterRolloutWaiting
	}
	live, err := m.liveAuthorization(ctx, c)
	if err != nil {
		return err
	}
	if _, err := m.candidate.PublishReaders(ctx, logger, live); err != nil {
		return err
	}
	return portworkload.ErrVoterRolloutWaiting
}

// A voter recheck can only observe the readers. It must never publish a
// template or adopt a new StatefulSet while authorizing a disruption.
func (m *Manager) checkPublishedReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) error {
	in := portworkload.Transition(c)
	if in.ReadReplicas == 0 {
		return nil
	}
	sts, actual, err := m.readReaderPublication(ctx, c)
	if err != nil {
		return err
	}
	if actual != in.ReaderTarget {
		return portworkload.ErrVoterRolloutWaiting
	}
	return m.verifyReaders(ctx, logger, c, sts)
}

func (m *Manager) readReaderPublication(ctx context.Context, c *api.OpenBaoCluster) (*appsv1.StatefulSet, string, error) {
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	if err := m.reader.Get(ctx, key, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return sts, "", nil // Only an accepted creation has an empty source and UID.
		}
		return nil, "", err
	}
	if !portworkload.IsReaderSet(c, sts) || sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return nil, "", portworkload.ErrVoterRolloutWaiting
	}
	actual, err := portworkload.RollingTarget(sts)
	return sts, actual, err
}

// Verify the original set, the mounted bytes and each ready, healthy reader.
func (m *Manager) verifyReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	in := portworkload.Transition(c)
	if string(sts.UID) != in.ReaderUID || !poolConverged(sts, in.ReadReplicas) || !portworkload.CurrentReplicasReady(sts) || portworkload.VoterPartition(sts) != 0 ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != in.ResolvedImage {
		return portworkload.ErrVoterRolloutWaiting
	}
	if err := m.rollout.CheckReaderConfig(ctx, c, sts); err != nil {
		return err
	}
	for ordinal := range in.ReadReplicas {
		pod, err := resourceapply.ReadStatefulSetPod(ctx, m.reader, sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil || !portworkload.ReadyWithPublishedConfig(sts, pod) {
			return portworkload.ErrVoterRolloutWaiting
		}
		healthy, err := m.podHealthy(ctx, logger, c, pod.Name)
		if err != nil || !healthy {
			return portworkload.ErrVoterRolloutWaiting
		}
		current, err := resourceapply.ReadStatefulSetPod(ctx, m.reader, sts, pod.Name)
		if err != nil || current.UID != pod.UID || !portworkload.ReadyWithPublishedConfig(sts, current) {
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	current := &appsv1.StatefulSet{}
	err := m.reader.Get(ctx, client.ObjectKeyFromObject(sts), current)
	if err != nil || current.UID != sts.UID || current.ResourceVersion != sts.ResourceVersion {
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}

func poolConverged(sts *appsv1.StatefulSet, replicas int32) bool {
	return sts.DeletionTimestamp == nil && sts.Status.ObservedGeneration >= sts.Generation &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas &&
		sts.Status.ReadyReplicas == replicas && sts.Status.UpdatedReplicas == replicas &&
		sts.Status.CurrentRevision != "" && sts.Status.CurrentRevision == sts.Status.UpdateRevision
}
