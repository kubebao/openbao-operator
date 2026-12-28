package rolling

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

var errPartitionRetry = errors.New("StatefulSet partition update requires retry")

// Starting an upgrade acquires a full partition. Only a fresh start can
// raise it. A resumed rollout observes the live boundary before any write.
func (m *Manager) lockUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) error {
	if !m.executionTemplateObserved(sts, cluster) {
		return fmt.Errorf("%w: waiting for the published voter template", errPartitionRetry)
	}
	return m.partitionError(ctx, sts, resourceapply.PatchVoterRollout(ctx, m.client, sts, portworkload.WithPartition(sts, replicas)))
}

func (m *Manager) partitionError(ctx context.Context, observed *appsv1.StatefulSet, err error) error {
	if err == nil {
		return nil
	}
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: %w", errPartitionRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	// A lost reply can follow a committed release. Never infer that the
	// target is ready or retry the old patch against a newer observation.
	if operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsInterruptedResponse(err) {
		current := &appsv1.StatefulSet{}
		if readErr := m.jobReader().Get(ctx, client.ObjectKeyFromObject(observed), current); readErr != nil ||
			current.UID != observed.UID || current.ResourceVersion != observed.ResourceVersion {
			return fmt.Errorf("%w: reobserve voter partition after uncertain write: %w", errPartitionRetry, err)
		}
	}
	return fmt.Errorf("failed to update StatefulSet partition: %w", err)
}

// Observe the target once. Revision, readiness, image and the deletion
// preconditions must refer to the same Pod, even across a recreation.
func (m *Manager) observeTarget(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, name string) (*corev1.Pod, error) {
	if !m.executionTemplateObserved(sts, cluster) {
		return nil, fmt.Errorf("%w: waiting for the accepted voter template", errPartitionRetry)
	}
	if sts.Status.UpdateRevision == "" {
		return nil, nil
	}
	pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, name)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return nil, fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

func (m *Manager) waitForPodHealthy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
	if err := failUpgradeIfStartedTimeout(cluster, podHealthTimeout(podName, cluster)); err != nil {
		return false, err
	}
	return m.podHealthy(ctx, logger, cluster, podName)
}

// statefulSetTemplateCurrent binds the rendered template to the desired cluster
// generation without comparing an image tag with its verified digest.
func statefulSetTemplateCurrent(sts *appsv1.StatefulSet, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return sts.Annotations[constants.AnnotationClusterGeneration] == strconv.FormatInt(cluster.Generation, 10) &&
		sts.Status.ObservedGeneration >= sts.Generation
}
