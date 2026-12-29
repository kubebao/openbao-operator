package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ReadVoterRestartConfig returns the Pod spec and configuration that a retained
// voter would use after a restart. It can restore a missing ConfigMap key from
// render, but reports it as unavailable until a later pass observes it.
func (m *Manager) ReadVoterRestartConfig(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, render func() (string, error),
) (*corev1.PodSpec, string, bool, error) {
	source, ready, err := m.voterRestartSource(ctx, sts)
	if err != nil {
		return nil, "", false, err
	}
	name := resourceidentity.ConfigMapNameForPoolWithRevision(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter,
		portworkload.StableVoterRevision(cluster))
	content, available, err := m.readPublishedVoterConfig(ctx, cluster, source, name, render)
	return &source.Spec.Template.Spec, content, available && ready, err
}

// voterRestartSource returns the StatefulSet with the template of the revision
// that its voters run. A partition over the whole pool recreates voters from
// currentRevision, which can use other inputs than the published template.
// A verified Pod can identify a missing mount before it becomes Ready.
// Report readiness separately so only the repair can proceed in that case.
func (m *Manager) voterRestartSource(ctx context.Context, sts *appsv1.StatefulSet) (*appsv1.StatefulSet, bool, error) {
	status := sts.Status
	if status.CurrentRevision == status.UpdateRevision || sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts, true, nil
	}
	if portworkload.VoterPartition(sts) < status.Replicas || status.UpdatedReplicas != 0 {
		return nil, false, fmt.Errorf("waiting for the voter rollout on StatefulSet %s/%s", sts.Namespace, sts.Name)
	}
	name := sts.Name + "-0"
	pod, err := m.voterPod(ctx, sts, name)
	if err != nil {
		return nil, false, fmt.Errorf("read retained voter %s/%s: %w", sts.Namespace, name, err)
	}
	if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
		pod.Labels[appsv1.StatefulSetRevisionLabel] != status.CurrentRevision {
		return nil, false, fmt.Errorf("cannot confirm the revision of retained voter %s/%s", sts.Namespace, name)
	}
	source := sts.DeepCopy()
	source.Spec.Template.Annotations = pod.Annotations
	source.Spec.Template.Spec = pod.Spec
	return source, portworkload.PodReady(pod), nil
}

// RecordLegacyOwner adds the owner UID to a StatefulSet from an earlier release.
// It verifies the controller reference and changes no other field.
func (m *Manager) RecordLegacyOwner(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if m.checkTopology == nil {
		return fmt.Errorf("topology check is required before recording the owner UID")
	}
	if err := m.checkTopology(ctx, cluster); err != nil {
		return err
	}
	_, err := m.backfillStatefulSetProvenance(ctx, cluster, sts.DeepCopy())
	return err
}
