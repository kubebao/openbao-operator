//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	e2ehelpers "github.com/kubebao/openbao-operator/test/e2e/helpers"
)

func readNativeRaft(ctx context.Context, f *framework.Framework, cluster *openbaov1alpha1.OpenBaoCluster, role string) (portopenbao.RaftConfigurationResponse, portopenbao.RaftAutopilotStateResponse, error) {
	output, err := runRaftJWTCommand(ctx, f, cluster, role, "bao read -format=json sys/storage/raft/configuration\nbao read -format=json sys/storage/raft/autopilot/state")
	var membership struct {
		Data portopenbao.RaftConfigurationResponse `json:"data"`
	}
	var health struct {
		Data portopenbao.RaftAutopilotStateResponse `json:"data"`
	}
	if err != nil {
		return membership.Data, health.Data, err
	}
	decoder := json.NewDecoder(strings.NewReader(output))
	if err := decoder.Decode(&membership); err != nil {
		return membership.Data, health.Data, err
	}
	err = decoder.Decode(&health)
	return membership.Data, health.Data, err
}

func runRaftJWTCommand(ctx context.Context, f *framework.Framework, cluster *openbaov1alpha1.OpenBaoCluster, role, command string) (string, error) {
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		return "", err
	}
	address, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, f.Client, f.Namespace, cluster.Name)
	if err != nil {
		return "", err
	}
	script := fmt.Sprintf(`set -eu
export BAO_ADDR=%q BAO_CACERT=/ca/ca.crt BAO_TLS_SERVER_NAME=%q BAO_CLIENT_TIMEOUT=10s
BAO_TOKEN=$(bao write -field=token auth/jwt-operator/login role=%q jwt=@/jwt/token)
export BAO_TOKEN
%s`, address, "openbao-cluster-"+cluster.Name+".local", role, command)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "scale-client-" + uuid.NewString()[:8], Namespace: f.Namespace,
			Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name, constants.LabelOpenBaoComponent: constants.ComponentBackup}},
		Spec: corev1.PodSpec{
			ServiceAccountName: "default", AutomountServiceAccountToken: ptr.To(false), RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(100)),
				RunAsGroup: ptr.To(int64(1000)), FSGroup: ptr.To(int64(1000)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Volumes: []corev1.Volume{
				{Name: "ca", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: cluster.Name + "-tls-ca", Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
				}}},
				{Name: "jwt", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
					ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: "openbao-internal", ExpirationSeconds: ptr.To(int64(3600)), Path: "token"},
				}}}}},
			},
			Containers: []corev1.Container{{Name: "bao", Image: cluster.Spec.Image, ImagePullPolicy: corev1.PullIfNotPresent,
				Command: []string{"/bin/sh", "-ec"}, Args: []string{script},
				VolumeMounts: []corev1.VolumeMount{{Name: "ca", MountPath: "/ca", ReadOnly: true}, {Name: "jwt", MountPath: "/jwt", ReadOnly: true}},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false),
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			}},
		},
	}
	defer func() { _ = e2ehelpers.DeletePodBestEffort(ctx, f.Client, f.Namespace, pod.Name) }()
	result, err := e2ehelpers.RunPodUntilCompletion(ctx, cfg, f.Client, pod, 2*time.Minute)
	if err != nil {
		return "", err
	}
	if result.Phase != corev1.PodSucceeded {
		return "", fmt.Errorf("authenticated Raft client failed: %s", result.Logs)
	}
	return strings.TrimSpace(result.Logs), nil
}
