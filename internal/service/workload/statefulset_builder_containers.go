package workload

import (
	"fmt"
	"path"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// renderPodTemplate builds the candidate before publication preserves any
// admission-locked fields or assigns a bootstrap creation ID.
func renderPodTemplate(in podInputs) (corev1.PodTemplateSpec, error) {
	s := in.settings
	// Copy the shared settings before adding the containers and volumes
	// that each render creates from scratch.
	resolved := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: s.labels, Annotations: s.annotations},
		Spec: corev1.PodSpec{
			SecurityContext:           s.securityContext,
			NodeSelector:              s.nodeSelector,
			Affinity:                  s.affinity,
			Tolerations:               s.tolerations,
			TopologySpreadConstraints: s.spread,
			ImagePullSecrets:          in.runtime.pullSecrets,
		},
	}
	template := resolved.DeepCopy()
	volumes, mounts := renderVolumes(in)
	template.Spec.ServiceAccountName = in.serviceAccount
	template.Spec.AutomountServiceAccountToken = ptr.To(false)
	template.Spec.ShareProcessNamespace = ptr.To(false)
	template.Spec.InitContainers = []corev1.Container{renderConfigInit(in.runtime.initImage, in.bootstrap.configMap != "")}
	template.Spec.Containers = []corev1.Container{renderOpenBao(in, mounts)}
	template.Spec.Volumes = volumes
	if !in.projectAPI {
		// Isolate a fresh restore target until managed handoff.
		template.Spec.EnableServiceLinks = ptr.To(false)
	}
	addSelfInitSecretInputs(&template.Spec, in.bootstrap.secrets)
	if err := validateAuditFileStoragePodMounts(&template.Spec); err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	return *template, nil
}

func containerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		ReadOnlyRootFilesystem:   ptr.To(true),
	}
}

func fieldEnv(name, field string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: field},
		},
	}
}

func renderConfigInit(image string, selfInit bool) corev1.Container {
	security := containerSecurity()
	security.RunAsNonRoot = ptr.To(true)
	init := corev1.Container{
		Name:            configInitContainerName,
		Image:           image,
		SecurityContext: security,
		Command:         []string{"/bao-init-config"},
		Args: []string{
			"-copy-wrapper=/bao-wrapper", "-copy-probe=/bao-probe",
			"--template", configTemplatePath, "--output", openBaoRenderedConfig,
		},
		Env: []corev1.EnvVar{
			fieldEnv(constants.EnvHostname, "metadata.name"),
			fieldEnv(constants.EnvPodIP, "status.podIP"),
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: configVolumeName, MountPath: openBaoConfigMountPath, ReadOnly: true},
			{Name: configRenderedVolumeName, MountPath: path.Dir(openBaoRenderedConfig)},
			{Name: utilsVolumeName, MountPath: "/utils"},
		},
	}
	if selfInit {
		init.Args = append(init.Args, "--self-init", configInitTemplatePath)
		init.VolumeMounts = append(init.VolumeMounts, corev1.VolumeMount{
			Name: configInitVolumeName, MountPath: path.Dir(configInitTemplatePath), ReadOnly: true,
		})
	}
	return init
}

func renderOpenBao(in podInputs, mounts []corev1.VolumeMount) corev1.Container {
	rt := in.runtime
	var args []string
	if rt.watchCertificate {
		// OpenBao versions before 2.7 need the wrapper to signal certificate changes.
		args = append(args, "-watch-file="+constants.PathTLS+"/tls.crt")
	}
	args = append(args, "--", openBaoBinaryName, "server", "-config="+openBaoRenderedConfig)
	ports := []corev1.ContainerPort{
		{Name: "api", ContainerPort: constants.PortAPI, Protocol: corev1.ProtocolTCP},
		{Name: "cluster", ContainerPort: constants.PortCluster, Protocol: corev1.ProtocolTCP},
	}
	if rt.metricsPort != 0 {
		ports = append(ports, corev1.ContainerPort{Name: "metrics", ContainerPort: rt.metricsPort, Protocol: corev1.ProtocolTCP})
	}
	env := make([]corev1.EnvVar, 0, 6+len(in.seal.env))
	env = append(env,
		fieldEnv(constants.EnvHostname, "metadata.name"),
		fieldEnv(constants.EnvBaoK8sPodName, "metadata.name"),
		fieldEnv(constants.EnvBaoK8sNamespace, "metadata.namespace"),
		fieldEnv(constants.EnvPodIP, "status.podIP"),
		// The wrapper adds brackets to IPv6 literals after kubelet expansion.
		corev1.EnvVar{Name: constants.EnvBaoAPIAddr, Value: fmt.Sprintf("https://$(%s):%d", constants.EnvPodIP, constants.PortAPI)},
		// Keep new Raft database files readable only by the owner.
		corev1.EnvVar{Name: "UMASK", Value: "0077"},
	)
	if in.config.auditClaim != "" {
		env = append(env, corev1.EnvVar{Name: portopenbao.EnvAuditDirectory, Value: in.config.auditPath})
	}
	for _, variable := range in.seal.env {
		env = append(env, *variable.DeepCopy())
	}
	return corev1.Container{
		Name:            constants.ContainerBao,
		Image:           rt.image,
		SecurityContext: containerSecurity(),
		Command:         []string{constants.PathWrapperBinary},
		Args:            args,
		Env:             env,
		Resources:       *in.settings.resources.DeepCopy(),
		Ports:           ports,
		VolumeMounts:    mounts,
		StartupProbe: &corev1.Probe{
			ProbeHandler:        rt.probe("startup", "5s"),
			InitialDelaySeconds: portworkload.StartupProbeInitialDelaySeconds,
			TimeoutSeconds:      10,
			PeriodSeconds:       portworkload.StartupProbePeriodSeconds,
			FailureThreshold:    rt.startupFailures,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:     rt.probe("liveness", "4s"),
			TimeoutSeconds:   5,
			PeriodSeconds:    10,
			FailureThreshold: 6,
		},
		ReadinessProbe: &corev1.Probe{
			// Kubernetes starts this probe after the startup probe passes.
			ProbeHandler:     rt.probe("readiness", "10s"),
			TimeoutSeconds:   10,
			PeriodSeconds:    10,
			FailureThreshold: 6,
		},
	}
}
