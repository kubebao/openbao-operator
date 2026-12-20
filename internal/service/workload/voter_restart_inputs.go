package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ReadVoterRestartConfig reads the configuration a retained voter would mount.
// A replica-only reduction must not publish the pending cluster spec.
func (m *Manager) ReadVoterRestartConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (*corev1.PodSpec, string, error) {
	pod, hash, err := m.voterRestartTemplate(ctx, cluster, sts)
	if err != nil {
		return nil, "", err
	}
	volume, found := findVolume(pod.Volumes, configVolumeName)
	if !found || volume.ConfigMap == nil || volume.ConfigMap.Name == "" || len(volume.ConfigMap.Items) != 0 {
		return nil, "", fmt.Errorf("cannot identify the voter configuration for StatefulSet %s/%s", sts.Namespace, sts.Name)
	}
	key := client.ObjectKey{Namespace: sts.Namespace, Name: volume.ConfigMap.Name}
	cm := &corev1.ConfigMap{}
	if err := m.reader.Get(ctx, key, cm); err != nil {
		return nil, "", fmt.Errorf("read voter ConfigMap %s: %w", key, err)
	}
	if err := resourceownership.RequirePublishedInputOwnerProof("check voter configuration", cm, cluster); err != nil {
		return nil, "", err
	}
	content := cm.Data[configFileName]
	if cm.DeletionTimestamp != nil || content == "" || computeConfigHash(content) != hash {
		return nil, "", fmt.Errorf("waiting for voter ConfigMap %s to match the published configuration", key)
	}
	return pod, content, nil
}

func (m *Manager) voterRestartTemplate(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (*corev1.PodSpec, string, error) {
	status := sts.Status
	if status.CurrentRevision == "" || status.UpdateRevision == "" {
		return nil, "", fmt.Errorf("waiting for voter revisions on StatefulSet %s/%s", sts.Namespace, sts.Name)
	}
	if status.CurrentRevision == status.UpdateRevision || sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		template := &sts.Spec.Template
		return &template.Spec, template.Annotations[configHashAnnotation], nil
	}
	// A partitioned StatefulSet recreates Pods below the partition from
	// currentRevision. Only use a representative Pod if the whole pool is held.
	if voterPartition(sts) < status.Replicas || status.UpdatedReplicas != 0 {
		return nil, "", fmt.Errorf("waiting for the voter rollout on StatefulSet %s/%s", sts.Namespace, sts.Name)
	}
	if portworkload.DeferredVoterPromotion(cluster, sts) && cluster.Spec.Replicas < *sts.Spec.Replicas {
		return m.promotedRestartTemplate(ctx, cluster, sts)
	}
	pod, err := m.voterPod(ctx, sts, 0)
	if err != nil {
		return nil, "", err
	}
	if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
		pod.Labels[appsv1.StatefulSetRevisionLabel] != status.CurrentRevision {
		return nil, "", fmt.Errorf("cannot confirm the retained voter revision for %s/%s-0", sts.Namespace, sts.Name)
	}
	return &pod.Spec, pod.Annotations[configHashAnnotation], nil
}

// In 0.7 the retained voters and their replacements read the same mutable
// config.hcl. Keep the retained Pod's startup inputs, but verify the current
// bytes against the template that published them.
func (m *Manager) promotedRestartTemplate(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (*corev1.PodSpec, string, error) {
	name := resourceidentity.ConfigMapNameWithRevision(cluster, portworkload.StableVoterRevision(cluster))
	matches := func(spec *corev1.PodSpec) bool {
		v, ok := findVolume(spec.Volumes, configVolumeName)
		return ok && v.ConfigMap != nil && v.ConfigMap.Name == name && len(v.ConfigMap.Items) == 0 &&
			!ptr.Deref(v.ConfigMap.Optional, false)
	}
	if !matches(&sts.Spec.Template.Spec) {
		return nil, "", fmt.Errorf("waiting for the promoted voter template to mount ConfigMap %s", name)
	}
	var retained *corev1.PodSpec
	for ordinal := range *sts.Spec.Replicas {
		pod, err := m.voterPod(ctx, sts, ordinal)
		if err != nil {
			return nil, "", err
		}
		if portworkload.CompareVoterImage(sts, pod) != portworkload.PrefixUnchanged ||
			!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			pod.UID == "" || !isPodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.CurrentRevision ||
			!matches(&pod.Spec) {
			return nil, "", fmt.Errorf("waiting for promoted voter %s-%d to match the retained revision and configuration mount", sts.Name, ordinal)
		}
		if ordinal == 0 {
			retained = &pod.Spec
		}
	}
	return retained, sts.Spec.Template.Annotations[configHashAnnotation], nil
}
