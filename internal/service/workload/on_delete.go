package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// AdoptVoters changes only a settled legacy pool. OnDelete exposes the
// template even if an administrator or the node controller deletes a Pod.
func (m *Manager) AdoptVoters(ctx context.Context, c *api.OpenBaoCluster, sts *appsv1.StatefulSet) (bool, error) {
	if sts == nil {
		return false, nil
	}
	legacy := sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType
	if sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" || sts.Annotations[constants.AnnotationVoterRetryReset] != "" ||
		legacy && (portworkload.VoterPartition(sts) != 0 || c.Status.Upgrade != nil || c.Status.RollingPreparation() != nil) {
		return true, fmt.Errorf("voter StatefulSet %s has an unfinished legacy rollout: finish or recover it with the previous controller before migrating", sts.Name)
	}
	if !legacy {
		return false, nil
	}
	if _, stamped := sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; !stamped {
		return true, m.RecordLegacyOwner(ctx, c, sts)
	}
	if !portworkload.RepairAllowed(c) || c.Status.OperationLock != nil ||
		!portworkload.InstalledPool(c, sts, constants.LabelValueOpenBaoWorkloadPoolVoter) ||
		!portworkload.RevisionsSettled(sts) || !portworkload.CurrentReplicasReady(sts) || sts.Status.UpdatedReplicas != *sts.Spec.Replicas ||
		readVoterTemplate(sts).changesVersion(c) {
		return true, nil
	}
	if err := (StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}).RequireBoundPool(c, sts); err != nil {
		return true, err
	}
	if err := m.checkPoolPods(ctx, sts, func(_ int32, pod *corev1.Pod) bool { return podUsesConfig(pod, sts) }); err != nil {
		return true, err
	}
	if err := m.checkTopology(ctx, c); err != nil {
		return true, err
	}
	next := sts.DeepCopy()
	next.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	return true, resourceapply.PatchVoterRollout(ctx, m.client, sts, next)
}

func (spec StatefulSetSpec) approvedTarget(c *api.OpenBaoCluster, existing *appsv1.StatefulSet) bool {
	in := portworkload.Transition(c)
	if in == nil {
		return false
	}
	lock, p := c.Status.OperationLock, c.Status.Upgrade
	if lock == nil || lock.Operation != api.ClusterOperationUpgrade || lock.Holder != constants.UpgradeLockHolder ||
		p.Failure != nil || p.CompletedAt != nil || p.FromVersion != c.Status.CurrentVersion || p.ExecutionID == "" {
		return false
	}
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		if spec.RollingTarget != in.ReaderTarget || spec.Replicas != in.ReadReplicas {
			return false
		}
		if existing == nil {
			return in.ReaderUID == "" && in.ReaderSource == ""
		}
		actual, err := portworkload.RollingTarget(existing)
		return err == nil && string(existing.UID) == in.ReaderUID && actual == in.ReaderSource && portworkload.IsReaderSet(c, existing)
	}
	if existing == nil || string(existing.UID) != in.VoterUID || existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return false
	}
	actual, err := portworkload.RollingTarget(existing)
	return err == nil && actual == in.VoterSource && spec.RollingTarget == in.VoterTarget &&
		existing.Annotations[constants.AnnotationPublicationFence] == in.VoterFence && spec.Replicas == in.Replicas
}

func (m *Manager) prepareOnDelete(ctx context.Context, c *api.OpenBaoCluster, spec StatefulSetSpec, existing, desired *appsv1.StatefulSet, content string) error {
	portworkload.SetImagePullPolicies(existing, &desired.Spec.Template.Spec)
	key, err := portworkload.TemplateFingerprint(portworkload.StoredTemplate(&desired.Spec.Template))
	if err != nil {
		return err
	}
	desired.Annotations[constants.AnnotationVoterRolloutTemplate] = key
	if existing == nil || !c.Status.Initialized {
		return nil
	}
	if spec.RollingTarget != "" {
		return nil
	}
	v := readVoterTemplate(existing)
	actual, err := portworkload.TemplateFingerprint(portworkload.StoredTemplate(&existing.Spec.Template))
	if err != nil {
		return err
	}
	hold := c.Status.Upgrade != nil || c.Status.RollingPreparation() != nil || pendingVersionUpgrade(c) || v.changesVersion(c)
	if !hold && (v.hasReplacementHold(c) || actual != key && c.Status.CurrentVersion != "" && (v.hasDistinctRevisions() || existing.Status.ObservedGeneration < existing.Generation)) {
		hold = actual == key || !m.canCorrectUnavailableVoter(ctx, c, v, actual, spec.Replicas)
	}
	if hold {
		if err := m.restoreMountedConfig(ctx, c, existing, configMapNameForSpec(c, spec), content); err != nil {
			return err
		}
		return portworkload.ErrVoterTemplateRolloutPending
	}
	if actual != key {
		desired.Annotations[constants.AnnotationVoterRolloutPending] = key
	}
	return m.checkTopology(ctx, c)
}

func (m *Manager) rollOrdinary(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet) (recon.Result, error) {
	pending := sts.Annotations[constants.AnnotationVoterRolloutPending]
	if pending == "" || c.Status.OperationLock != nil || c.Status.RollingPreparation() != nil || readVoterTemplate(sts).changesVersion(c) {
		return recon.Result{}, nil
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	digest, err := portworkload.TemplateFingerprint(portworkload.StoredTemplate(&sts.Spec.Template))
	if err != nil || digest != pending || digest != sts.Annotations[constants.AnnotationVoterRolloutTemplate] {
		return wait, fmt.Errorf("cannot verify the published template of voter StatefulSet %s", sts.Name)
	}
	authorize := func(_ string) error {
		live := &api.OpenBaoCluster{}
		if err := m.reader.Get(ctx, client.ObjectKeyFromObject(c), live); err != nil {
			return err
		}
		if !portworkload.CurrentRollingRequest(c, live) || !live.Status.Initialized || live.Status.Upgrade != nil || live.Status.RollingPreparation() != nil || live.Status.OperationLock != nil ||
			!resourceownership.HasOwnerProof(sts, live) {
			return portworkload.ErrVoterRolloutWaiting
		}
		return nil
	}
	result, err := m.RollVoters(ctx, logger, c, sts, authorize)
	if err != nil {
		return m.voterRolloutHeld(logger, c, nil, err)
	}
	if !result.Converged {
		return wait, nil
	}
	next := sts.DeepCopy()
	delete(next.Annotations, constants.AnnotationVoterRolloutObservation)
	delete(next.Annotations, constants.AnnotationVoterRolloutPending)
	return wait, resourceapply.PatchVoterRollout(ctx, m.client, sts, next)
}

func markPoolAttempt(c *api.OpenBaoCluster, spec StatefulSetSpec, desired *appsv1.StatefulSet) {
	if spec.RollingTarget != "" && portworkload.Transition(c) != nil {
		metav1.SetMetaDataAnnotation(&desired.ObjectMeta, constants.AnnotationPoolAttempt, c.Status.Upgrade.ExecutionID)
	}
}

// A later same-version edit can repair one unavailable voter on this
// exact publication. A healthy rollout stays fixed until convergence.
func (m *Manager) canCorrectUnavailableVoter(ctx context.Context, c *api.OpenBaoCluster, v voterTemplate, actual string, replicas int32) bool {
	sts := v.sts
	if actual != sts.Annotations[constants.AnnotationVoterRolloutPending] || actual != v.marker ||
		sts.Annotations[constants.AnnotationVoterReplacement] != "" || !observedVoterRevision(sts) || v.currentGeneration(c) ||
		*sts.Spec.Replicas != replicas || c.Status.OperationLock != nil {
		return false
	}
	unavailable := false
	err := m.checkPoolPods(ctx, sts, func(_ int32, pod *corev1.Pod) bool {
		if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) {
			return false
		}
		if !portworkload.PodReady(pod) {
			if unavailable || !portworkload.AtPublishedRevision(sts, pod) {
				return false
			}
			unavailable = true
		}
		return true
	})
	return err == nil && unavailable
}
