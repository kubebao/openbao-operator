package workload

import (
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ValidateAuditFileStorageTemplate checks the workload that would be applied, including admission-locked fields.
// It performs no cluster I/O and is used before preparing a Raft membership change.
func (m *Manager) ValidateAuditFileStorageTemplate(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, existing *appsv1.StatefulSet) error {
	_, hasRetainedAuditVolume := statefulSetVolume(existing, auditFileStorageVolumeName)
	if !portopenbao.HasAuditFileStorage(cluster) && !hasRetainedAuditVolume {
		return nil
	}
	desired, err := buildStatefulSetForSpec(cluster, "", cluster.Status.Initialized, spec, m.platform)
	if err != nil {
		return fmt.Errorf("failed to build StatefulSet for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	if existing == nil {
		return nil // The builder already validated all new mounts.
	}
	return preserveAndValidateStatefulSetTemplate(desired, existing)
}

func preserveAndValidateStatefulSetTemplate(desired, existing *appsv1.StatefulSet) error {
	if statefulSetAuditFileStorageRequiresRecreate(desired, existing) {
		return fmt.Errorf("%w: StatefulSet %s/%s does not include the requested audit file storage volume and mount; recreate the StatefulSet or create a new workload revision so the locked pod-template fields can be applied", ErrAuditFileStorageStatefulSetRequiresRecreate, existing.Namespace, existing.Name)
	}
	// Preserve admission-locked fields before validating the template that will be applied.
	preserveLockedStatefulSetTemplateFields(desired, existing)
	if err := validateAuditFileStoragePodMounts(&desired.Spec.Template.Spec); err != nil {
		return fmt.Errorf("cannot reuse audit file storage on StatefulSet %s/%s: %w", existing.Namespace, existing.Name, err)
	}
	return nil
}

// validateAuditFileStoragePodMounts checks the effective template, including
// mounts retained from an existing StatefulSet.
func validateAuditFileStoragePodMounts(pod *corev1.PodSpec) error {
	for _, containers := range [][]corev1.Container{pod.Containers, pod.InitContainers} {
		for _, container := range containers {
			for _, mount := range container.VolumeMounts {
				if mount.Name != auditFileStorageVolumeName {
					continue
				}
				if err := portopenbao.ValidateAuditFileStorageMountPath(mount.MountPath); err != nil {
					return err
				}
				// bao-wrapper must resolve bao using the image's PATH. A
				// runtime override could include the writable audit directory.
				if slices.ContainsFunc(container.Env, func(env corev1.EnvVar) bool { return env.Name == "PATH" }) {
					return fmt.Errorf("%w: cannot override PATH in a container that mounts audit file storage", portopenbao.ErrAuditFileStorageMountBoundary)
				}
			}
		}
	}
	return nil
}
