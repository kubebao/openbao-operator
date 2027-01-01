package snapshot

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestValidatePreUpgradeSnapshotPrerequisites(t *testing.T) {
	t.Parallel()
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "backup-token", Namespace: "default"}}
	reader := fake.NewClientBuilder().WithObjects(token).Build()
	for _, tc := range []struct {
		name      string
		backup    *openbaov1alpha1.BackupSchedule
		wantError string
	}{
		{"missing config", nil, "backup configuration is required"},
		{"missing auth", &openbaov1alpha1.BackupSchedule{}, "authentication is required"},
		{"blank role", &openbaov1alpha1.BackupSchedule{JWTAuthRole: " "}, "authentication is required"},
		{"blank token", &openbaov1alpha1.BackupSchedule{TokenSecretRef: &corev1.LocalObjectReference{Name: " "}}, "authentication is required"},
		{"JWT without endpoint", &openbaov1alpha1.BackupSchedule{JWTAuthRole: "backup"}, ""},
		{"static token", &openbaov1alpha1.BackupSchedule{TokenSecretRef: &corev1.LocalObjectReference{Name: token.Name}}, ""},
		{"missing static token", &openbaov1alpha1.BackupSchedule{TokenSecretRef: &corev1.LocalObjectReference{Name: "missing"}}, "default/missing not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Namespace, cluster.Spec.Backup = token.Namespace, tc.backup
			err := ValidatePreUpgradeSnapshotPrerequisites(t.Context(), reader, cluster)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestHardenedSnapshotPrerequisitesWithJWT(t *testing.T) {
	t.Parallel()
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		JWTAuthRole:    "backup",
		TokenSecretRef: &corev1.LocalObjectReference{Name: "fallback"},
		Target:         openbaov1alpha1.BackupTarget{Bucket: "backups"},
	}
	validate := func() error {
		return ValidatePreUpgradeSnapshotPrerequisites(t.Context(), nil, cluster)
	}
	require.ErrorContains(t, validate(), "spec.network.egressRules")
	cluster.Spec.Network = &openbaov1alpha1.NetworkConfig{
		EgressRules: []networkingv1.NetworkPolicyEgressRule{{}},
	}
	require.ErrorContains(t, validate(), "port-scoped")
	cluster.Spec.Network.EgressRules[0] = testExplicitSnapshotEgressRule()
	require.ErrorContains(t, validate(), "ambient credentials")
	cluster.Spec.Backup.Target.RoleARN = "arn:aws:iam::123456789012:role/openbao-backup"
	require.NoError(t, validate())
}

func testExplicitSnapshotEgressRule() networkingv1.NetworkPolicyEgressRule {
	port := intstr.FromInt32(443)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": "objectstore",
					},
				},
			},
		},
		Ports: []networkingv1.NetworkPolicyPort{
			{
				Protocol: func() *corev1.Protocol {
					protocol := corev1.ProtocolTCP
					return &protocol
				}(),
				Port: &port,
			},
		},
	}
}
