package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// EnsureVoterRestartConfig returns the Pod spec and configuration that a retained
// voter would use after a restart. It can restore a missing ConfigMap key from
// render, but reports it as unavailable until a later pass observes it.
func (m *Manager) EnsureVoterRestartConfig(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, render func() (string, error),
) (*corev1.PodSpec, string, bool, error) {
	source, ready, err := m.voterRestartSource(ctx, sts)
	if err != nil {
		return nil, "", false, err
	}
	name := resourceidentity.ConfigMapNameForPoolWithRevision(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter,
		portworkload.StableVoterRevision(cluster))
	content, available, err := m.ensureMountedConfig(ctx, cluster, source, name, render)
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
	pod, err := m.poolPod(ctx, sts.Namespace, name)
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
	if m.readTopology == nil {
		return fmt.Errorf("topology check is required before recording the owner UID")
	}
	if err := m.checkTopology(ctx, cluster); err != nil {
		return err
	}
	_, err := m.backfillStatefulSetProvenance(ctx, cluster, sts.DeepCopy())
	return err
}

// RepairPoolConfig can replace a missing mounted key while image verification
// is blocked. The template supplies both its key and the expected content hash.
func (m *Manager) RepairPoolConfig(ctx context.Context, cluster *api.OpenBaoCluster, spec StatefulSetSpec, render func() (string, error)) error {
	if m.readTopology == nil || !portworkload.RepairAllowed(cluster) {
		return nil
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: statefulSetNameForSpec(cluster, spec)}
	if err := m.reader.Get(ctx, key, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !portworkload.InstalledPool(cluster, sts, spec.Pool) {
		return nil
	}
	source, _, err := m.voterRestartSource(ctx, sts)
	if err != nil {
		return err
	}
	_, _, err = m.ensureMountedConfig(ctx, cluster, source, configMapNameForSpec(cluster, spec), func() (string, error) {
		content, err := render()
		if err != nil {
			return "", err
		}
		if err = m.confirmPoolSnapshot(ctx, sts); err != nil {
			return "", err
		}
		if err = m.checkTopology(ctx, cluster); err != nil {
			return "", err
		}
		return content, nil
	})
	return err
}

func (m *Manager) confirmPoolSnapshot(ctx context.Context, observed *appsv1.StatefulSet) error {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(observed), live); err != nil {
		return err
	}
	if live.UID != observed.UID || live.ResourceVersion != observed.ResourceVersion || live.DeletionTimestamp != nil {
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}
