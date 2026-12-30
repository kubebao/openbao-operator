package workload

import (
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// OpenBaoContainerImage returns the image requested for the OpenBao container.
func OpenBaoContainerImage(spec *corev1.PodSpec) string {
	if c := FindContainer(spec.Containers, constants.ContainerBao); c != nil {
		return c.Image
	}
	return ""
}

// ConfigInitContainerImage returns the image of the configuration renderer.
func ConfigInitContainerImage(spec *corev1.PodSpec) string {
	if c := FindContainer(spec.InitContainers, constants.ContainerConfigInit); c != nil {
		return c.Image
	}
	return ""
}

// The renderer reads the HCL and optional bootstrap files, then writes
// the server configuration, wrapper and probe binaries to shared volumes.
var rendererVolumes = [...]string{
	constants.VolumeConfig, constants.VolumeConfigInit, constants.VolumeConfigRendered,
	constants.VolumeSelfInitInputs, constants.VolumeUtils,
}

// ReadyWithPublishedConfig also checks the inputs that render the server
// configuration. Pod admission can change them without changing the revision label.
func ReadyWithPublishedConfig(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	if !ReadyOnPublication(sts, pod) {
		return false
	}
	template := &sts.Spec.Template
	if template.Annotations[constants.AnnotationConfigHash] != pod.Annotations[constants.AnnotationConfigHash] {
		return false
	}
	for _, name := range rendererVolumes {
		a, _ := FindVolume(template.Spec.Volumes, name)
		b, _ := FindVolume(pod.Spec.Volumes, name)
		if !equality.Semantic.DeepEqual(a, b) {
			return false
		}
	}
	return consumesConfig(template.Spec.InitContainers, pod.Spec.InitContainers, constants.ContainerConfigInit) &&
		consumesConfig(template.Spec.Containers, pod.Spec.Containers, constants.ContainerBao)
}

// Follow the source projection through the renderer's output directory to
// the file passed to the server. Ignore unrelated mounts added at admission.
func consumesConfig(want, got []corev1.Container, container string) bool {
	expected, actual := FindContainer(want, container), FindContainer(got, container)
	if expected == nil || actual == nil {
		return expected == actual
	}
	if actual.Image != expected.Image || !slices.Equal(actual.Command, expected.Command) || !slices.Equal(actual.Args, expected.Args) {
		return false
	}
	if container == constants.ContainerConfigInit {
		wantEnv, gotEnv := rendererEnvironment(expected.Env), rendererEnvironment(actual.Env)
		if wantEnv == nil || gotEnv == nil || !equality.Semantic.DeepEqual(wantEnv, gotEnv) {
			return false
		}
	}
	for _, name := range rendererVolumes {
		a, _ := FindVolumeMount(expected.VolumeMounts, name)
		b, _ := FindVolumeMount(actual.VolumeMounts, name)
		if !equality.Semantic.DeepEqual(a, b) {
			return false
		}
	}
	return true
}

// Compare only the variables read by bao-config-init. A nil result means
// conflicting declarations make the input ambiguous, even on the template.
func rendererEnvironment(env []corev1.EnvVar) map[string]corev1.EnvVar {
	inputs := make(map[string]corev1.EnvVar, 3)
	for _, v := range env {
		switch v.Name {
		case constants.EnvHostname, constants.EnvPodIP, constants.EnvConfigSourceHash:
		default:
			continue
		}
		// Kubernetes defaults ObjectFieldSelector.apiVersion to v1.
		if src := v.ValueFrom; src != nil && src.FieldRef != nil && src.FieldRef.APIVersion == "" {
			v.ValueFrom = src.DeepCopy()
			v.ValueFrom.FieldRef.APIVersion = "v1"
		}
		if prior, ok := inputs[v.Name]; ok && !equality.Semantic.DeepEqual(prior, v) {
			return nil
		}
		inputs[v.Name] = v
	}
	return inputs
}

// FindVolume looks up a volume by name.
func FindVolume(volumes []corev1.Volume, name string) (corev1.Volume, bool) {
	for _, volume := range volumes {
		if volume.Name == name {
			return volume, true
		}
	}
	return corev1.Volume{}, false
}

// FindVolumeMount looks up a volume mount by name.
func FindVolumeMount(mounts []corev1.VolumeMount, name string) (corev1.VolumeMount, bool) {
	for _, mount := range mounts {
		if mount.Name == name {
			return mount, true
		}
	}
	return corev1.VolumeMount{}, false
}

// FindContainer looks up a container by name.
func FindContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}
