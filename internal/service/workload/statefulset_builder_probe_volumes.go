package workload

import (
	"fmt"
	"path"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func (rt podRuntime) probe(mode, timeout string) corev1.ProbeHandler {
	// Connect to loopback and verify the certificate against the serving name.
	cmd := []string{
		constants.PathProbeBinary, "-mode=" + mode,
		fmt.Sprintf("-addr=https://127.0.0.1:%d", constants.PortAPI), "-timeout=" + timeout,
	}
	if rt.probeServerName != "" {
		cmd = append(cmd, "-servername="+rt.probeServerName)
	}
	if rt.probeCAFile != "" {
		cmd = append(cmd, "-ca-file="+rt.probeCAFile)
	}
	return corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: cmd}}
}

// mountedVolume pairs a projection with its mount in the OpenBao container.
type mountedVolume struct {
	volume corev1.Volume
	mount  corev1.VolumeMount
}

func readOnlyVolume(name, mountPath string, source corev1.VolumeSource) mountedVolume {
	return mountedVolume{
		volume: corev1.Volume{Name: name, VolumeSource: source},
		mount:  corev1.VolumeMount{Name: name, MountPath: mountPath, ReadOnly: true},
	}
}

func secretProjection(name, mountPath, secret string, items []corev1.KeyToPath) mountedVolume {
	return readOnlyVolume(name, mountPath, corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{
			SecretName: secret, DefaultMode: ptr.To(secretFileMode), Items: items,
		},
	})
}

func serviceAccountProjection() mountedVolume {
	return readOnlyVolume(kubeAPIAccessVolumeName, serviceAccountMountPath, corev1.VolumeSource{
		Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: ptr.To(serviceAccountFileMode),
			Sources: []corev1.VolumeProjection{
				{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
					Path: "token", ExpirationSeconds: ptr.To(serviceAccountTokenExpirationSeconds),
				}},
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: kubeRootCAConfigMapName},
					Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
				}},
				{DownwardAPI: &corev1.DownwardAPIProjection{
					Items: []corev1.DownwardAPIVolumeFile{{
						Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
					}},
				}},
			},
		},
	})
}

func configVolume(name, configMap string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: configMap}},
	}}
}

func emptyDir(name string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
}

func claimVolume(name, claim string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
	}}
}

// renderVolumes preserves the order of both lists in existing Pod templates.
// The data volume comes from the StatefulSet claim template.
func renderVolumes(in podInputs) ([]corev1.Volume, []corev1.VolumeMount) {
	c := in.config
	// Reserve space for the four base volumes, API access, TLS and both
	// bootstrap projections. Optional features can grow either list.
	capacity := 8 + len(in.seal.projections)
	volumes := make([]corev1.Volume, 0, capacity)
	volumes = append(volumes,
		configVolume(configVolumeName, c.configMap),
		emptyDir(configRenderedVolumeName),
		emptyDir(tmpVolumeName),
		emptyDir(utilsVolumeName),
	)
	mounts := make([]corev1.VolumeMount, 0, capacity)
	mounts = append(mounts,
		corev1.VolumeMount{Name: configVolumeName, MountPath: openBaoConfigMountPath, ReadOnly: true},
		corev1.VolumeMount{Name: configRenderedVolumeName, MountPath: path.Dir(openBaoRenderedConfig)},
		corev1.VolumeMount{Name: dataVolumeName, MountPath: openBaoDataPath},
		corev1.VolumeMount{Name: tmpVolumeName, MountPath: "/tmp"},
	)
	add := func(v mountedVolume) {
		volumes = append(volumes, v.volume)
		mounts = append(mounts, v.mount)
	}
	if in.projectAPI {
		add(serviceAccountProjection())
	}
	if c.tlsSecret != "" {
		add(secretProjection(tlsVolumeName, openBaoTLSMountPath, c.tlsSecret, nil))
	}
	if c.cacheClaim != "" {
		volumes = append(volumes, claimVolume(acmeCacheVolumeName, c.cacheClaim))
	}
	if c.mountCache {
		mounts = append(mounts, corev1.VolumeMount{Name: acmeCacheVolumeName, MountPath: portopenbao.ACMESharedCacheMountPath})
	}
	if c.auditClaim != "" {
		volumes = append(volumes, claimVolume(auditFileStorageVolumeName, c.auditClaim))
		mounts = append(mounts, corev1.VolumeMount{
			Name: auditFileStorageVolumeName, MountPath: c.auditPath, SubPathExpr: portopenbao.AuditFileStoragePodSubPathExpr,
		})
	}
	if c.pluginDir {
		volumes = append(volumes, emptyDir(pluginVolumeName))
		mounts = append(mounts, corev1.VolumeMount{Name: pluginVolumeName, MountPath: openBaoPluginPath})
	}
	for _, projection := range in.seal.projections {
		add(mountedVolume{volume: *projection.volume.DeepCopy(), mount: *projection.mount.DeepCopy()})
	}
	if in.bootstrap.configMap != "" {
		volumes = append(volumes, configVolume(configInitVolumeName, in.bootstrap.configMap))
	}
	mounts = append(mounts, corev1.VolumeMount{Name: utilsVolumeName, MountPath: "/utils", ReadOnly: true})
	return volumes, mounts
}
