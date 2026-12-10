package workload

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
