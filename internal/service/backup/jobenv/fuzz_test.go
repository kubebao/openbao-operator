package jobenv

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func FuzzBackupJWTEnvBuilders(f *testing.F) {
	f.Add(true, "custom-role", true, true, "https://s3.example", "bucket-a", "prefix", " Standard ")
	f.Add(false, "", true, false, "", "bucket-b", "", "")
	f.Add(true, "", false, false, "", "bucket-c", "", "invalid")

	f.Fuzz(func(t *testing.T, oidcEnabled bool, configuredRole string, hasTokenSecret, hasRoleARN bool, endpoint, bucket, pathPrefix, strategy string) {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cluster-a",
				Namespace: "default",
			},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Replicas: 3,
				SelfInit: &openbaov1alpha1.SelfInitConfig{
					Enabled: true,
					OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: oidcEnabled},
				},
				Backup: &openbaov1alpha1.BackupSchedule{
					JWTAuthRole: strings.TrimSpace(configuredRole),
					Target: openbaov1alpha1.BackupTarget{
						Provider:   constants.StorageProviderS3,
						Endpoint:   sanitizeJobenvText(endpoint, "https://s3.example"),
						Bucket:     sanitizeJobenvText(bucket, "backups"),
						PathPrefix: sanitizeJobenvText(pathPrefix, ""),
					},
				},
			},
		}
		if hasRoleARN {
			cluster.Spec.Backup.Target.RoleARN = "arn:aws:iam::123456789012:role/test"
		}
		if hasTokenSecret {
			cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "backup-token"}
		}

		opts := Options{
			ClientConfig: portopenbao.ClientConfig{
				JWTAuthStrategy:                strategy,
				RateLimitQPS:                   1.5,
				RateLimitBurst:                 4,
				CircuitBreakerFailureThreshold: 3,
			},
		}
		env := BuildEnvVars(cluster, opts, "/var/run/secrets/tokens/openbao-token")
		got := envMap(env)
		if len(got) != len(env) {
			t.Fatal("BuildEnvVars produced duplicate environment variable names")
		}
		assertAuthEnvVars(t, got, cluster, opts)
	})
}

func sanitizeJobenvText(input, fallback string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(input, "\x00", ""))
	if trimmed == "" {
		return fallback
	}
	if len(trimmed) > 128 {
		return trimmed[:128]
	}
	return trimmed
}
