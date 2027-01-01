package workload

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

var configKeyPattern = regexp.MustCompile(`^config-[a-f0-9]{64}\.hcl$`)

// configChanged reports whether the proposed HCL differs from the
// source selected by the published template.
func configChanged(sts *appsv1.StatefulSet, content string) bool {
	return sts.Spec.Template.Annotations[configHashAnnotation] != computeConfigHash(content)
}

func configKey(hash string) string {
	return "config-" + hash + ".hcl"
}

// Keep the original key only while it still identifies the same bytes.
func nextConfigKey(sts *appsv1.StatefulSet, key, hash string) string {
	if sts != nil && key == configFileName && sts.Spec.Template.Annotations[configHashAnnotation] == hash {
		return key
	}
	return configKey(hash)
}

// mountedConfigKey resolves the file that the init container reads. A
// template without an items list reads the original config.hcl key directly.
func mountedConfigKey(sts *appsv1.StatefulSet, name string) (string, bool) {
	v, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || v.ConfigMap == nil || v.ConfigMap.Name != name || ptr.Deref(v.ConfigMap.Optional, false) {
		return "", false
	}
	items := v.ConfigMap.Items
	if len(items) == 0 {
		return configFileName, true
	}
	key := configKey(sts.Spec.Template.Annotations[configHashAnnotation])
	return key, configKeyPattern.MatchString(key) && len(items) == 1 &&
		items[0] == (corev1.KeyToPath{Key: key, Path: configFileName})
}

// New pools select their configuration by digest. Keep existing unprojected
// volumes until the first HCL edit. A revert also uses a digest key, so a
// replacement Pod can always read the bytes selected by its revision.
func bindConfig(existing, desired *appsv1.StatefulSet, name string) {
	oldKey, ok := mountedConfigKey(existing, name)
	hash := desired.Spec.Template.Annotations[configHashAnnotation]
	key := nextConfigKey(existing, oldKey, hash)
	if (existing != nil && !ok) || key == configFileName {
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

func (v voterTemplate) configCleanupCandidate() bool {
	sts := v.sts
	s := sts.Status
	if sts.DeletionTimestamp != nil || sts.Spec.Replicas == nil || s.ObservedGeneration < sts.Generation ||
		portworkload.ServingRevision(sts) == "" || s.UpdateRevision == "" || s.Replicas != *sts.Spec.Replicas ||
		s.UpdatedReplicas != s.Replicas || s.ReadyReplicas != s.Replicas {
		return false
	}
	// Old Pods can still mount this key until their replacements converge.
	return portworkload.RevisionsSettled(sts) && portworkload.ServingReplicas(sts) == s.Replicas
}

func (m *Manager) canRetireConfig(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	template := readVoterTemplate(sts)
	if !template.configCleanupCandidate() {
		return false, nil
	}
	updated, err := m.podsUseConfig(ctx, sts)
	if err != nil {
		return false, err
	}
	// A newer publication can land during the ConfigMap or Pod reads.
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return false, err
	}
	if live.UID != sts.UID || live.Generation != sts.Generation || live.Status.UpdateRevision != sts.Status.UpdateRevision ||
		!readVoterTemplate(live).configCleanupCandidate() {
		return false, fmt.Errorf("StatefulSet %s changed before configuration cleanup", sts.Name)
	}
	return updated, nil
}

// Status can lag behind Pod replacement. Even after the revisions converge,
// keep all inputs until every Pod selects the published configuration.
func (m *Manager) podsUseConfig(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	expected, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || expected.ConfigMap == nil || sts.Spec.Selector == nil || len(sts.Spec.Selector.MatchLabels) == 0 {
		return false, nil
	}
	var pods corev1.PodList
	if err := m.reader.List(ctx, &pods, client.InNamespace(sts.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil {
		return false, err
	}
	if len(pods.Items) != int(*sts.Spec.Replicas) {
		return false, nil
	}
	for i := range pods.Items {
		if !podUsesConfig(&pods.Items[i], sts) {
			return false, nil
		}
	}
	return true, nil
}

func podUsesConfig(pod *corev1.Pod, sts *appsv1.StatefulSet) bool {
	return pod != nil && pod.UID != "" && resourceownership.IsStatefulSetPod(pod, sts) && portworkload.ReadyWithPublishedConfig(sts, pod)
}

// Read sources and write preconditions together. ApplyObserved rejects a
// stale update if another writer adds a source after this read.
func (m *Manager) configForWrite(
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
	if err := resourceownership.RequireOwnerProof("publish workload configuration", observed, cluster); err != nil {
		return nil, err
	}
	if observed.DeletionTimestamp != nil {
		return nil, fmt.Errorf("waiting for ConfigMap %s to finish deletion", name)
	}
	cm.UID, cm.ResourceVersion, cm.ManagedFields = observed.UID, observed.ResourceVersion, observed.ManagedFields
	for k, source := range observed.Data {
		if k == configFileName || configKeyPattern.MatchString(k) {
			cm.Data[k] = source
		}
	}
	return cm, nil
}

func (m *Manager) applyConfig(ctx context.Context, cluster *api.OpenBaoCluster, cm *corev1.ConfigMap) (client.Object, error) {
	// ConfigMaps share the API's 1 MiB payload limit with Secrets. Refuse
	// staging before a write. Never evict a live revision to make room.
	size := 0
	for _, content := range cm.Data {
		size += len(content)
	}
	if size > corev1.MaxSecretSize {
		return nil, apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("ConfigMap").GroupKind(), cm.Name,
			field.ErrorList{field.TooLong(field.NewPath("data"), "", corev1.MaxSecretSize)})
	}
	if err := resourceapply.PrepareOwned(cm, cluster, m.scheme); err != nil {
		return nil, err
	}
	return resourceapply.ApplyObserved(ctx, m.client, cm, "")
}

// stageConfig returns a conditional rollback only for a new repair source.
func (m *Manager) stageConfig(ctx context.Context, cluster *api.OpenBaoCluster,
	existing *appsv1.StatefulSet, name, content string,
) (*corev1.ConfigMap, error) {
	cm, err := m.configForWrite(ctx, cluster, name)
	if err != nil {
		return nil, err
	}
	hash := computeConfigHash(content)
	if existing == nil {
		// Another create or a retry can have staged a different source.
		// Neither can retire entries until there is an observed workload.
		cm.Data[configKey(hash)] = content
		_, err = m.applyConfig(ctx, cluster, cm)
		return nil, err
	}
	next, err := m.retainSources(ctx, cluster, existing, cm, hash, content)
	if err != nil {
		return nil, err
	}
	written, err := m.applyConfig(ctx, cluster, cm)
	if err != nil || next == "" || !readVoterTemplate(existing).hasDistinctRevisions() {
		return nil, err
	}
	// A failed repair can leave both revisions live indefinitely. Save only
	// the state before this addition, conditional on the exact staged write.
	delete(cm.Data, next)
	cm.UID, cm.ResourceVersion = written.GetUID(), written.GetResourceVersion()
	return cm, nil
}

// retainSources keeps the active and proposed inputs. Return a key only
// when this publication adds a new source that a rejected repair can undo.
func (m *Manager) retainSources(ctx context.Context, cluster *api.OpenBaoCluster, existing *appsv1.StatefulSet,
	cm *corev1.ConfigMap, hash, content string,
) (string, error) {
	if err := resourceownership.RequireOwnerProof("publish workload configuration", existing, cluster); err != nil {
		return "", err
	}
	key, ok := mountedConfigKey(existing, cm.Name)
	if !ok {
		return "", fmt.Errorf("cannot identify the configuration mounted from ConfigMap %s", cm.Name)
	}
	accepted := existing.Spec.Template.Annotations[configHashAnnotation]
	next := nextConfigKey(existing, key, hash)
	_, present := cm.Data[next]
	active := map[string]string{next: content}
	if accepted != hash {
		old, found := cm.Data[key]
		if !found || computeConfigHash(old) != accepted {
			return "", fmt.Errorf("restore ConfigMap %s key %s matching the accepted configuration %s before changing it",
				cm.Name, key, accepted)
		}
		active[key] = old
	}
	maps.Copy(cm.Data, active)
	if len(cm.Data) > len(active) {
		retire, err := m.canRetireConfig(ctx, existing)
		if err != nil {
			return "", err
		}
		if retire {
			cm.Data = active
		}
	}
	if present || accepted == hash {
		return "", nil
	}
	return next, nil
}

// A timeout or lost response can mean the template was accepted.
func publicationRejected(cause error) bool {
	return apierrors.IsForbidden(cause) || apierrors.IsInvalid(cause) || apierrors.IsBadRequest(cause) ||
		apierrors.IsRequestEntityTooLargeError(cause) || apierrors.IsConflict(cause)
}

func (m *Manager) discardRejectedConfig(
	ctx context.Context, existing *appsv1.StatefulSet, before *corev1.ConfigMap, cause error,
) error {
	if before == nil || !publicationRejected(cause) || before.UID == "" || before.ResourceVersion == "" {
		return nil
	}
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return err
	}
	key, ok := mountedConfigKey(live, before.Name)
	if !ok || live.UID != existing.UID || live.Generation != existing.Generation || live.DeletionTimestamp != nil ||
		configChanged(live, before.Data[key]) {
		return nil
	}
	if _, err := resourceapply.ApplyObserved(ctx, m.client, before, ""); err != nil {
		return fmt.Errorf("discard rejected configuration: %w", err)
	}
	return nil
}

type mountedConfigState uint8

const (
	mountUnusable mountedConfigState = iota
	mountMissing
	mountVerified
)

// Only a missing ConfigMap or key permits repair. A hash mismatch, a
// terminating map or an unknown projection must block replacement.
func readMountedConfig(
	ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, name string,
) (string, mountedConfigState, error) {
	key, ok := mountedConfigKey(sts, name)
	if !ok {
		return "", mountUnusable, nil
	}
	config := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, config); err != nil {
		if apierrors.IsNotFound(err) {
			return "", mountMissing, nil
		}
		return "", mountUnusable, err
	}
	if err := resourceownership.RequirePublishedInputOwnerProof("observe mounted configuration", config, cluster); err != nil {
		return "", mountUnusable, err
	}
	if config.DeletionTimestamp != nil {
		return "", mountUnusable, nil
	}
	content, found := config.Data[key]
	if !found {
		return "", mountMissing, nil
	}
	if configChanged(sts, content) {
		return "", mountUnusable, nil
	}
	return content, mountVerified, nil
}

// ensureMountedConfig repairs only the published bytes. After a write,
// wait for a later pass to verify what the replacement Pod will mount.
func (m *Manager) ensureMountedConfig(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, name string, render func() (string, error),
) (string, bool, error) {
	content, state, err := readMountedConfig(ctx, m.reader, cluster, sts, name)
	if err != nil || state != mountMissing || render == nil {
		return content, state == mountVerified, err
	}
	content, err = render()
	if err != nil {
		return "", false, err
	}
	return "", false, m.restoreMountedConfig(ctx, cluster, sts, name, content)
}

// A hold permits recovery only if the render reproduces the accepted source.
// Retain the inputs for other revisions and never fall back to another key.
func (m *Manager) restoreMountedConfig(ctx context.Context, cluster *api.OpenBaoCluster,
	sts *appsv1.StatefulSet, name, content string,
) error {
	key, ok := mountedConfigKey(sts, name)
	if !ok || configChanged(sts, content) {
		return nil
	}
	cm, err := m.configForWrite(ctx, cluster, name)
	if err != nil {
		return err
	}
	if _, found := cm.Data[key]; found {
		return nil
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("restore mounted configuration", sts, cluster,
		api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return err
	}
	cm.Data[key] = content
	_, err = m.applyConfig(ctx, cluster, cm)
	return err
}
