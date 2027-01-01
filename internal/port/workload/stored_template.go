package workload

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// RollingTarget identifies the voter count and template on both sides of
// publication. A fingerprint annotation can survive a template edit.
func RollingTarget(sts *appsv1.StatefulSet) (string, error) {
	n, err := VoterReplicaCount(sts)
	if err != nil {
		return "", err
	}
	digest, err := TemplateFingerprint(StoredTemplate(&sts.Spec.Template))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("v1:%d:%s", n, digest), nil
}

// StoredTemplate normalizes the Kubernetes defaults that can differ
// between a rendered Pod template and the stored StatefulSet.
func StoredTemplate(template *corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
	t := template.DeepCopy()
	s := &t.Spec
	if s.RestartPolicy == corev1.RestartPolicyAlways {
		s.RestartPolicy = ""
	}
	if s.DNSPolicy == corev1.DNSClusterFirst {
		s.DNSPolicy = ""
	}
	if s.DeprecatedServiceAccount == s.ServiceAccountName {
		s.DeprecatedServiceAccount = ""
	}
	if s.SchedulerName == corev1.DefaultSchedulerName {
		s.SchedulerName = ""
	}
	if s.EnableServiceLinks != nil && *s.EnableServiceLinks == corev1.DefaultEnableServiceLinks {
		s.EnableServiceLinks = nil
	}
	if ptr.Deref(s.TerminationGracePeriodSeconds, 0) == corev1.DefaultTerminationGracePeriodSeconds {
		s.TerminationGracePeriodSeconds = nil
	}
	normalizeVolumes(s.Volumes)
	normalizeContainers(s.Containers)
	normalizeContainers(s.InitContainers)
	return t
}

func normalizeVolumes(volumes []corev1.Volume) {
	for i := range volumes {
		v := &volumes[i]
		if v.ConfigMap != nil && ptr.Deref(v.ConfigMap.DefaultMode, 0) == corev1.ConfigMapVolumeSourceDefaultMode {
			v.ConfigMap.DefaultMode = nil
		}
		if v.Projected != nil {
			v.VolumeSource = DefaultedProjectedVolumeSource(v.VolumeSource)
			for _, item := range v.Projected.Sources {
				if item.DownwardAPI != nil {
					for _, file := range item.DownwardAPI.Items {
						defaultFieldRef(file.FieldRef)
					}
				}
			}
		}
	}
}

func defaultFieldRef(field *corev1.ObjectFieldSelector) {
	if field != nil && field.APIVersion == "v1" {
		field.APIVersion = ""
	}
}

// SetImagePullPolicies keeps the installed policy for an unchanged image.
// On a new image, supply its default so apply cannot keep a previous tag's
// policy. A policy set by the render always takes precedence.
func SetImagePullPolicies(existing *appsv1.StatefulSet, spec *corev1.PodSpec) {
	var previous *corev1.PodSpec
	if existing != nil {
		previous = &existing.Spec.Template.Spec
	} else {
		previous = &corev1.PodSpec{}
	}
	resolvePolicies(previous.Containers, spec.Containers)
	resolvePolicies(previous.InitContainers, spec.InitContainers)
}

func resolvePolicies(before, after []corev1.Container) {
	for i := range after {
		c := &after[i]
		if c.ImagePullPolicy != "" {
			continue
		}
		c.ImagePullPolicy = defaultPullPolicy(c.Image)
		for j := range before {
			old := &before[j]
			if old.Name == c.Name && old.Image == c.Image && old.ImagePullPolicy != "" {
				c.ImagePullPolicy = old.ImagePullPolicy
				break
			}
		}
	}
}

// The last path component distinguishes a tag from a registry port.
// An untagged digest does not imply the latest tag.
func defaultPullPolicy(image string) corev1.PullPolicy {
	ref, _, digest := strings.Cut(image, "@")
	_, tag, tagged := strings.Cut(ref[strings.LastIndexByte(ref, '/')+1:], ":")
	if tag == "latest" || (!tagged && !digest) {
		return corev1.PullAlways
	}
	return corev1.PullIfNotPresent
}

func normalizeContainers(containers []corev1.Container) {
	for i := range containers {
		c := &containers[i]
		if c.TerminationMessagePath == corev1.TerminationMessagePathDefault {
			c.TerminationMessagePath = ""
		}
		if c.TerminationMessagePolicy == corev1.TerminationMessageReadFile {
			c.TerminationMessagePolicy = ""
		}
		if c.ImagePullPolicy == defaultPullPolicy(c.Image) {
			c.ImagePullPolicy = ""
		}
		for _, env := range c.Env {
			if env.ValueFrom != nil {
				defaultFieldRef(env.ValueFrom.FieldRef)
			}
		}
		for _, probe := range []*corev1.Probe{c.StartupProbe, c.LivenessProbe, c.ReadinessProbe} {
			if probe != nil && probe.SuccessThreshold == 1 {
				probe.SuccessThreshold = 0
			}
		}
	}
}

// DefaultedProjectedVolumeSource applies the API server defaults for projected volumes, which
// the rendered volume leaves unset, so a StatefulSet read back from the API server compares
// equal to the one the operator renders.
func DefaultedProjectedVolumeSource(source corev1.VolumeSource) corev1.VolumeSource {
	if source.Projected == nil {
		return source
	}
	source = *source.DeepCopy()
	if source.Projected.DefaultMode == nil {
		source.Projected.DefaultMode = ptr.To(corev1.ProjectedVolumeSourceDefaultMode)
	}
	for i := range source.Projected.Sources {
		token := source.Projected.Sources[i].ServiceAccountToken
		if token != nil && token.ExpirationSeconds == nil {
			token.ExpirationSeconds = ptr.To(int64(3600))
		}
	}
	return source
}
