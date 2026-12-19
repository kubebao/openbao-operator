package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// ReadVoterRestartConfig reads the configuration a retained voter would mount.
// A replica-only reduction must not publish the pending cluster spec.
func (m *Manager) ReadVoterRestartConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (*corev1.PodSpec, string, error) {
	pod, hash, err := m.voterRestartTemplate(ctx, sts)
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

func (m *Manager) voterRestartTemplate(ctx context.Context, sts *appsv1.StatefulSet) (*corev1.PodSpec, string, error) {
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
