package workload

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

var voterConfigKeyPattern = regexp.MustCompile(`^config-[a-f0-9]{64}\.hcl$`)

// VoterConfigChanged reports whether the proposed HCL differs from the
// source selected by the published voter template.
func VoterConfigChanged(sts *appsv1.StatefulSet, content string) bool {
	return sts.Spec.Template.Annotations[configHashAnnotation] != computeConfigHash(content)
}

func voterConfigKey(hash string) string {
	return "config-" + hash + ".hcl"
}

// Keep the original key only while it still identifies the same bytes.
func nextVoterConfigKey(sts *appsv1.StatefulSet, key, hash string) string {
	if key == configFileName && sts.Spec.Template.Annotations[configHashAnnotation] == hash {
		return key
	}
	return voterConfigKey(hash)
}

// mountedVoterConfigKey resolves the file that the init container reads. A
// template without an items list reads the original config.hcl key directly.
func mountedVoterConfigKey(sts *appsv1.StatefulSet, name string) (string, bool) {
	v, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || v.ConfigMap == nil || v.ConfigMap.Name != name || ptr.Deref(v.ConfigMap.Optional, false) {
		return "", false
	}
	items := v.ConfigMap.Items
	if len(items) == 0 {
		return configFileName, true
	}
	key := voterConfigKey(sts.Spec.Template.Annotations[configHashAnnotation])
	return key, voterConfigKeyPattern.MatchString(key) && len(items) == 1 &&
		items[0] == (corev1.KeyToPath{Key: key, Path: configFileName})
}

// Keep installed templates unchanged until their first HCL edit. After that
// edit, even a revert selects the source by digest. Older init images still
// read the same path and need no knowledge of the ConfigMap layout.
func bindVoterConfig(existing, desired *appsv1.StatefulSet, name string) {
	oldKey, ok := mountedVoterConfigKey(existing, name)
	hash := desired.Spec.Template.Annotations[configHashAnnotation]
	key := nextVoterConfigKey(existing, oldKey, hash)
	if !ok || key == configFileName {
		return
	}
	pod := &desired.Spec.Template.Spec
	// The locked volumes still refer to the observed template.
	pod.Volumes = slices.Clone(pod.Volumes)
	for i := range pod.Volumes {
		v := &pod.Volumes[i]
		if v.Name == configVolumeName {
			v.ConfigMap = v.ConfigMap.DeepCopy()
			v.ConfigMap.Items = []corev1.KeyToPath{{Key: key, Path: configFileName}}
		}
	}
	for i := range pod.InitContainers {
		c := &pod.InitContainers[i]
		if c.Name == configInitContainerName {
			c.Env = append(c.Env, corev1.EnvVar{Name: constants.EnvConfigSourceHash, Value: hash})
		}
	}
}

func (v voterTemplate) configCleanupCandidate(cluster *api.OpenBaoCluster) bool {
	sts := v.sts
	s := sts.Status
	if sts.DeletionTimestamp != nil || sts.Spec.Replicas == nil || s.ObservedGeneration < sts.Generation ||
		s.CurrentRevision == "" || s.UpdateRevision == "" || s.Replicas != *sts.Spec.Replicas ||
		s.UpdatedReplicas != s.Replicas || s.ReadyReplicas != s.Replicas {
		return false
	}
	if v.blueGreenOnDelete(cluster) {
		return s.Replicas > 0 && !v.hasReplacementHold()
	}
	// A rolling partition can recreate an old voter until the revisions converge.
	return s.CurrentRevision == s.UpdateRevision && s.CurrentReplicas == s.Replicas
}

func (m *Manager) canRetireVoterConfig(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
) (bool, error) {
	template := readVoterTemplate(sts)
	if !template.configCleanupCandidate(cluster) {
		return false, nil
	}
	if template.blueGreenOnDelete(cluster) {
		if updated, err := m.onDeleteVotersUseTemplate(ctx, sts); err != nil || !updated {
			return false, err
		}
	}
	// A newer publication can land during the ConfigMap or Pod reads.
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return false, err
	}
	if live.UID != sts.UID || live.Generation != sts.Generation || live.Status.UpdateRevision != sts.Status.UpdateRevision ||
		!readVoterTemplate(live).configCleanupCandidate(cluster) {
		return false, fmt.Errorf("voter StatefulSet %s changed before configuration cleanup", sts.Name)
	}
	return true, nil
}

// OnDelete creates replacements from updateRevision but can leave currentRevision
// unchanged. Verify the source each live voter mounts before retiring keys.
func (m *Manager) onDeleteVotersUseTemplate(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	expected, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || expected.ConfigMap == nil {
		return false, nil
	}
	for ordinal := range *sts.Spec.Replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		if err := m.reader.Get(ctx, key, pod); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		volume, found := findVolume(pod.Spec.Volumes, configVolumeName)
		if !resourceownership.IsStatefulSetPod(pod, sts) || pod.UID == "" || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
			pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.UpdateRevision ||
			pod.Annotations[configHashAnnotation] != sts.Spec.Template.Annotations[configHashAnnotation] ||
			!found || !apiequality.Semantic.DeepEqual(volume.ConfigMap, expected.ConfigMap) {
			return false, nil
		}
	}
	return true, nil
}

// Read sources and write preconditions together. ApplyObserved rejects a
// stale update if another writer adds a source after this read.
func (m *Manager) voterConfigForWrite(
	ctx context.Context, cluster *api.OpenBaoCluster, name string,
) (*corev1.ConfigMap, error) {
	cm := workloadConfigMap(cluster, name, make(map[string]string))
	observed := &corev1.ConfigMap{}
	err := m.reader.Get(ctx, client.ObjectKeyFromObject(cm), observed)
	if apierrors.IsNotFound(err) {
		return cm, nil
	}
	if err != nil {
		return nil, err
	}
	if err := resourceownership.RequireOwnerProof("publish voter configuration", observed, cluster); err != nil {
		return nil, err
	}
	if observed.DeletionTimestamp != nil {
		return nil, fmt.Errorf("waiting for voter ConfigMap %s to finish deletion", name)
	}
	cm.UID, cm.ResourceVersion, cm.ManagedFields = observed.UID, observed.ResourceVersion, observed.ManagedFields
	for k, source := range observed.Data {
		if k == configFileName || voterConfigKeyPattern.MatchString(k) {
			cm.Data[k] = source
		}
	}
	return cm, nil
}

func (m *Manager) applyVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster, cm *corev1.ConfigMap) (client.Object, error) {
	if err := resourceapply.PrepareOwned(cm, cluster, m.scheme); err != nil {
		return nil, err
	}
	return resourceapply.ApplyObserved(ctx, m.client, cm, "")
}

// publishVoterConfig returns a conditional rollback only for a new repair source.
func (m *Manager) publishVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster,
	existing *appsv1.StatefulSet, name, content string,
) (*corev1.ConfigMap, error) {
	if err := resourceownership.RequireOwnerProof("publish voter configuration", existing, cluster); err != nil {
		return nil, err
	}
	key, ok := mountedVoterConfigKey(existing, name)
	if !ok {
		return nil, fmt.Errorf("cannot identify the voter configuration mounted from ConfigMap %s", name)
	}
	cm, err := m.voterConfigForWrite(ctx, cluster, name)
	if err != nil {
		return nil, err
	}
	hash := computeConfigHash(content)
	accepted := existing.Spec.Template.Annotations[configHashAnnotation]
	next := nextVoterConfigKey(existing, key, hash)
	_, present := cm.Data[next]
	active := map[string]string{next: content}
	if accepted != hash {
		old, found := cm.Data[key]
		if !found || computeConfigHash(old) != accepted {
			return nil, fmt.Errorf("restore ConfigMap %s key %s matching the accepted voter configuration %s before changing it",
				name, key, accepted)
		}
		active[key] = old
	}
	maps.Copy(cm.Data, active)
	if len(cm.Data) > len(active) {
		retire, err := m.canRetireVoterConfig(ctx, cluster, existing)
		if err != nil {
			return nil, err
		}
		if retire {
			cm.Data = active
		}
	}
	written, err := m.applyVoterConfig(ctx, cluster, cm)
	if err != nil || present || accepted == hash || !readVoterTemplate(existing).hasDistinctRevisions() {
		return nil, err
	}
	// A failed repair can leave both revisions live indefinitely. Save only
	// the state before this addition, conditional on the exact staged write.
	delete(cm.Data, next)
	cm.UID, cm.ResourceVersion = written.GetUID(), written.GetResourceVersion()
	return cm, nil
}

func (m *Manager) discardRejectedVoterConfig(
	ctx context.Context, existing *appsv1.StatefulSet, before *corev1.ConfigMap, cause error,
) error {
	// A timeout or lost response can mean the template was accepted.
	rejected := apierrors.IsForbidden(cause) || apierrors.IsInvalid(cause) || apierrors.IsBadRequest(cause) ||
		apierrors.IsRequestEntityTooLargeError(cause) || apierrors.IsConflict(cause)
	if !rejected || before == nil || before.UID == "" || before.ResourceVersion == "" {
		return nil
	}
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return err
	}
	key, ok := mountedVoterConfigKey(live, before.Name)
	if !ok || live.UID != existing.UID || live.Generation != existing.Generation || live.DeletionTimestamp != nil ||
		VoterConfigChanged(live, before.Data[key]) {
		return nil
	}
	if _, err := resourceapply.ApplyObserved(ctx, m.client, before, ""); err != nil {
		return fmt.Errorf("discard rejected voter configuration: %w", err)
	}
	return nil
}

// A hold permits recovery only if the render reproduces the accepted source.
// Retain the inputs for other revisions and never fall back to another key.
func (m *Manager) restoreHeldVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster,
	sts *appsv1.StatefulSet, name, content string,
) error {
	key, ok := mountedVoterConfigKey(sts, name)
	if !ok || VoterConfigChanged(sts, content) {
		return nil
	}
	cm, err := m.voterConfigForWrite(ctx, cluster, name)
	if err != nil {
		return err
	}
	if _, found := cm.Data[key]; found {
		return nil
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("restore voter configuration", sts, cluster,
		api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return err
	}
	cm.Data[key] = content
	_, err = m.applyVoterConfig(ctx, cluster, cm)
	return err
}
