package rolling

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) getVoterRolloutStatefulSet(ctx context.Context, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, int32, error) {
	sts := &appsv1.StatefulSet{}
	if err := m.jobReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts); err != nil {
		return nil, 0, fmt.Errorf("%w: observe voter rollout StatefulSet: %w", errRolloutRetry, err)
	}
	if sts.DeletionTimestamp != nil || !resourceownership.HasExactControllerOwnerReference(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, 0, fmt.Errorf("%w: cannot confirm voter StatefulSet ownership for %s", errRolloutRetry, sts.Name)
	}
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errRolloutRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.Inputs != nil && progress.Inputs.Replicas != replicas {
		return nil, 0, fmt.Errorf("%w: published voter count %d differs from accepted count %d", errRolloutRetry, replicas, progress.Inputs.Replicas)
	}
	return sts, replicas, nil
}

func (m *Manager) rollPublishedVoters(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, authorize func() error) (portworkload.VoterRollout, error) {
	in := portworkload.Transition(c)
	if sts.Annotations[constants.AnnotationVoterTemplateVersion] != c.Status.Upgrade.TargetVersion ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != in.ResolvedImage ||
		portworkload.ConfigInitContainerImage(&sts.Spec.Template.Spec) != in.ResolvedInitImage {
		return portworkload.VoterRollout{}, portworkload.ErrVoterRolloutWaiting
	}
	result, err := m.voterRolloutGuard.RollVoters(ctx, logger, c, sts, func(leader string) error {
		if err := authorize(); err != nil || leader == "" {
			return err
		}
		return permitStepDown(logger, c, leader)
	})
	if err != nil {
		return portworkload.VoterRollout{}, err
	}
	done, err := m.verifyVoterProgress(ctx, logger, c, sts, result)
	if result.Converged && !done {
		// Final probes can invalidate the inventory. Keep the last confirmed
		// ordinals until we can confirm the same voters through the probes.
		return portworkload.VoterRollout{}, err
	}
	p := c.Status.Upgrade
	p.CompletedPods = result.Completed
	p.CurrentPartition = in.Replicas
	for range result.Completed {
		p.CurrentPartition--
	}
	return result, err
}

func (m *Manager) verifyVoterProgress(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, result portworkload.VoterRollout) (bool, error) {
	p := c.Status.Upgrade
	if result.SteppingDown != "" {
		err := result.StepDownError
		if portopenbao.IsStatus(err, http.StatusUnauthorized) || portopenbao.IsStatus(err, http.StatusForbidden) {
			metricsFor(c).IncrementStepDownFailures()
			core.SetUpgradeFailed(&c.Status, upgrade.ReasonStepDownFailed, err.Error())
			return false, err
		}
		return false, nil
	}
	if p.LastStepDownTime != nil {
		logStepDown(logger, c, logging.EventStepDownCompleted, c.Status.ActiveLeader)
	}
	p.LastStepDownTime = nil
	if !result.Converged {
		return false, nil
	}
	pods := result.Pods
	if ready, err := m.poolHealthy(ctx, logger, c, sts, pods); err != nil || !ready {
		return false, err
	}
	// The API probes can span another replacement. Confirm the same UIDs.
	for i := range pods {
		pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, pods[i].Name)
		if err != nil || pod.UID != pods[i].UID || !portworkload.ReadyWithPublishedConfig(sts, pod) {
			return false, portworkload.ErrVoterRolloutWaiting
		}
	}
	current, _, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil || current.UID != sts.UID || current.ResourceVersion != sts.ResourceVersion {
		return false, portworkload.ErrVoterRolloutWaiting
	}
	return true, nil
}

func (m *Manager) poolHealthy(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	sts *appsv1.StatefulSet, pods []corev1.Pod,
) (bool, error) {
	if len(pods) != int(*sts.Spec.Replicas) {
		logger.Info("Waiting for the expected number of Pods", "statefulSet", sts.Name, "observed", len(pods), "expected", *sts.Spec.Replicas)
		return false, nil
	}
	for i := range pods {
		pod := &pods[i]
		if pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) || !portworkload.ReadyOnPublication(sts, pod) {
			logger.Info("Waiting for a Ready Pod on the published revision", "statefulSet", sts.Name, "pod", pod.Name, "revision", sts.Status.UpdateRevision)
			return false, nil
		}
		healthy, err := m.podHealthy(ctx, logger, cluster, pod.Name)
		if err != nil || !healthy {
			return false, err
		}
	}
	return true, nil
}

// Use the replacement's own timestamps so a controller restart does not
// reset the interval. Report newly confirmed ordinals after the status write.
func recordVoterDurations(c *api.OpenBaoCluster, before *api.UpgradeProgress, result portworkload.VoterRollout) {
	for _, ordinal := range result.Completed {
		if ordinal < 0 || int(ordinal) >= len(result.Pods) || slices.Contains(before.CompletedPods, ordinal) {
			continue
		}
		pod := &result.Pods[ordinal]
		if pod.CreationTimestamp.IsZero() || pod.CreationTimestamp.Before(before.StartedAt) {
			continue
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				if elapsed := condition.LastTransitionTime.Sub(pod.CreationTimestamp.Time); elapsed >= 0 {
					metricsFor(c).RecordPodDuration(elapsed.Seconds(), pod.Name)
				}
				break
			}
		}
	}
}
