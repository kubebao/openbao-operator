package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// A successful reader apply is not convergence. Verify the original set,
// the exact template, the mounted bytes and each ready, healthy reader.
func (m *Manager) transitionReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, roller portworkload.VoterRoller, publish bool) error {
	in := portworkload.Transition(c)
	if in.ReadReplicas == 0 {
		return nil
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	err := m.jobReader().Get(ctx, key, sts)
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return err
	}
	actual := ""
	if !missing {
		if !portworkload.IsReaderSet(c, sts) || sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
			return portworkload.ErrVoterRolloutWaiting
		}
		actual, err = portworkload.RollingTarget(sts)
		if err != nil {
			return err
		}
		if in.ReaderUID == "" && publish && actual == in.ReaderTarget && sts.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID {
			in.ReaderUID = string(sts.UID)
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	if string(sts.UID) != in.ReaderUID {
		return portworkload.ErrVoterRolloutWaiting
	}
	if actual != in.ReaderTarget {
		if !publish || actual != in.ReaderSource || m.candidate.PublishReaders == nil {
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
	return m.verifyReaders(ctx, logger, c, roller, sts)
}

func (m *Manager) verifyReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, roller portworkload.VoterRoller, sts *appsv1.StatefulSet) error {
	in := portworkload.Transition(c)
	if !poolConverged(sts, in.ReadReplicas) || !portworkload.CurrentReplicasReady(sts) || portworkload.VoterPartition(sts) != 0 ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != in.ResolvedImage {
		return portworkload.ErrVoterRolloutWaiting
	}
	if err := roller.CheckReaderConfig(ctx, c, sts); err != nil {
		return err
	}
	for ordinal := range in.ReadReplicas {
		pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil || !portworkload.ReadyWithPublishedConfig(sts, pod) {
			return portworkload.ErrVoterRolloutWaiting
		}
		healthy, err := m.podHealthy(ctx, logger, c, pod.Name)
		if err != nil || !healthy {
			return portworkload.ErrVoterRolloutWaiting
		}
		current, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, pod.Name)
		if err != nil || current.UID != pod.UID || !portworkload.ReadyWithPublishedConfig(sts, current) {
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	current, err := m.getReadReplicaStatefulSet(ctx, c)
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

func (m *Manager) getReadReplicaStatefulSet(ctx context.Context, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	stsKey := types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.ReadReplicaStatefulSetName(cluster),
	}
	if err := m.jobReader().Get(ctx, stsKey, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read-replica StatefulSet not found while preparing rolling upgrade")
		}
		return nil, fmt.Errorf("failed to get read-replica StatefulSet: %w", err)
	}
	return sts, nil
}
