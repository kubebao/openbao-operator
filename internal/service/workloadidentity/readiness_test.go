package workloadidentity

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func testReadinessScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add openbao scheme: %v", err)
	}
	return scheme
}

func TestEvaluateBackupReadiness(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionTrue || readiness.Reason != constants.ReasonAmbientIdentityAssumed {
		t.Fatalf("readiness = %#v, want true/%s", readiness, constants.ReasonAmbientIdentityAssumed)
	}
	if !strings.Contains(readiness.Message, "generated ServiceAccount") {
		t.Fatalf("message = %q, want generated ServiceAccount guidance", readiness.Message)
	}
	if !strings.Contains(readiness.FailureHint, "ServiceAccount") {
		t.Fatalf("failure hint = %q, want ServiceAccount guidance", readiness.FailureHint)
	}
}

func TestEvaluateBackupReadiness_ExplicitWorkloadIdentityIsNotAmbient(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
					RoleARN:  "arn:aws:iam::123456789012:role/openbao-backup",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionTrue || readiness.Reason != constants.ReasonWorkloadIdentityConfigured {
		t.Fatalf("readiness = %#v, want true/%s", readiness, constants.ReasonWorkloadIdentityConfigured)
	}
	if !strings.Contains(readiness.Message, "roleArn") {
		t.Fatalf("message = %q, want roleArn guidance", readiness.Message)
	}
}

func TestEvaluateBackupReadiness_HardenedRejectsAmbientStorageIdentity(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileHardened,
			Network: &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonSecurityViolation {
		t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonSecurityViolation)
	}
	if !strings.Contains(readiness.Message, "ambient credentials") {
		t.Fatalf("message = %q, want ambient credential rejection", readiness.Message)
	}
}

func TestEvaluateBackupReadiness_HardenedRejectsNonS3RoleARNAsAmbientStorageIdentity(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileHardened,
			Network: &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "gcs",
					Bucket:   "backups",
					RoleARN:  "arn:aws:iam::123456789012:role/openbao-backup",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonSecurityViolation {
		t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonSecurityViolation)
	}
	if !strings.Contains(readiness.Message, "ambient credentials") {
		t.Fatalf("message = %q, want ambient credential rejection", readiness.Message)
	}
}

func TestEvaluateBackupReadiness_HardenedRejectsBroadEgressRules(t *testing.T) {
	scheme := testReadinessScheme(t)
	port := intstr.FromInt32(443)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileHardened,
			Network: &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{
					{
						To: []networkingv1.NetworkPolicyPeer{
							{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}},
						},
						Ports: []networkingv1.NetworkPolicyPort{
							{Protocol: ptr.To(corev1.ProtocolTCP), Port: &port},
						},
					},
				},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
					RoleARN:  "arn:aws:iam::123456789012:role/openbao-backup",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonSecurityViolation {
		t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonSecurityViolation)
	}
	if !strings.Contains(readiness.Message, "spec.network.egressRules") {
		t.Fatalf("message = %q, want egress rule rejection", readiness.Message)
	}
}

func TestEvaluateBackupReadiness_HardenedRejectsStorageSkipVerify(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileHardened,
			Network: &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider:           "s3",
					Bucket:             "backups",
					RoleARN:            "arn:aws:iam::123456789012:role/openbao-backup",
					InsecureSkipVerify: true,
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonSecurityViolation {
		t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonSecurityViolation)
	}
	if !strings.Contains(readiness.Message, "TLS verification") {
		t.Fatalf("message = %q, want TLS verification rejection", readiness.Message)
	}
}

func TestEvaluateBackupReadiness_CrossSurfaceIdentityHint(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
			Unseal: &openbaov1alpha1.UnsealConfig{
				Type: "awskms",
				AWSKMS: &openbaov1alpha1.AWSKMSSealConfig{
					Region:   "eu-central-1",
					KMSKeyID: "alias/openbao",
				},
			},
			ServiceAccount: &openbaov1alpha1.ServiceAccountConfig{
				Annotations: map[string]string{
					"eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/openbao",
				},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup-role",
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
				},
			},
		},
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	readiness, err := EvaluateBackupReadiness(context.Background(), reader, cluster)
	if err != nil {
		t.Fatalf("EvaluateBackupReadiness() error = %v", err)
	}
	if !strings.Contains(readiness.Message, "do not inherit that identity automatically") {
		t.Fatalf("message = %q, want split identity guidance", readiness.Message)
	}
}

func testExplicitEgressRule() networkingv1.NetworkPolicyEgressRule {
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
				Protocol: ptr.To(corev1.ProtocolTCP),
				Port:     &port,
			},
		},
	}
}

func TestEvaluateExecutionReadiness_MissingCredentialsSecret(t *testing.T) {
	scheme := testReadinessScheme(t)
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()

	readiness, err := EvaluateExecutionReadiness(context.Background(), reader, Input{
		Operation:          OperationRestore,
		Namespace:          "default",
		ServiceAccountName: "demo-restore-serviceaccount",
		JWTAuthRole:        "restore-role",
		Target: openbaov1alpha1.BackupTarget{
			Provider:             "s3",
			Bucket:               "backups",
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "missing-creds"},
		},
	})
	if err != nil {
		t.Fatalf("EvaluateExecutionReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonCredentialsSecretMissing {
		t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonCredentialsSecretMissing)
	}
	if !strings.Contains(readiness.Message, "missing-creds") {
		t.Fatalf("message = %q, want missing Secret name", readiness.Message)
	}
}

func TestRestoreS3CredentialsReadiness(t *testing.T) {
	scheme := testReadinessScheme(t)
	for _, tc := range []struct {
		name              string
		profile           openbaov1alpha1.Profile
		key, secret, role string
		disposable, ready bool
	}{
		{"missing pair", openbaov1alpha1.ProfileHardened, "", "", "", false, false},
		{"blank key", openbaov1alpha1.ProfileHardened, " ", "test", "", false, false},
		{"blank secret", openbaov1alpha1.ProfileHardened, "test", "\n", "", false, false},
		{"pair", openbaov1alpha1.ProfileHardened, "test", "test", "", false, true},
		{"CA with role", openbaov1alpha1.ProfileHardened, "", "", "reader", false, true},
		{"Development", openbaov1alpha1.ProfileDevelopment, "", "", "", false, true},
		{"disposable reader", openbaov1alpha1.ProfileDevelopment, "", "", "", true, false},
		{"disposable pair", openbaov1alpha1.ProfileDevelopment, "test", "test", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Profile = tc.profile
			cluster.Spec.Network = &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()},
			}
			restore := &openbaov1alpha1.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
			restore.Spec.JWTAuthRole = "restore"
			restore.Spec.Source.Target = openbaov1alpha1.BackupTarget{
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "reader"},
				RoleARN:              tc.role,
			}
			if tc.disposable {
				restore.Spec.TargetLifecycle = openbaov1alpha1.RestoreTargetLifecycleDisposable
				restore.Annotations = map[string]string{constants.AnnotationRestoreTestSource: "uid"}
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: restore.Namespace, Name: "reader"},
				Data: map[string][]byte{
					"accessKeyId": []byte(tc.key), "secretAccessKey": []byte(tc.secret), "caCert": []byte("CA"),
				},
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
			got, err := EvaluateRestoreReadiness(t.Context(), reader, restore, cluster)
			if err != nil || (got.Status == metav1.ConditionTrue) != tc.ready ||
				(!tc.ready && got.Reason != constants.ReasonCredentialsSecretInvalid) {
				t.Fatalf("readiness = %+v, error = %v", got, err)
			}
		})
	}
}

func TestEvaluateRestoreReadiness_RequiresTokenSecretIdentityLabels(t *testing.T) {
	scheme := testReadinessScheme(t)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
		},
	}
	restore := &openbaov1alpha1.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-restore",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoRestoreSpec{
			Cluster:        "demo",
			TokenSecretRef: &corev1.LocalObjectReference{Name: "restore-token"},
			Source: openbaov1alpha1.RestoreSource{
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
				},
			},
		},
	}

	tests := []struct {
		name        string
		labels      map[string]string
		wantReady   bool
		wantMessage string
	}{
		{
			name:        "unlabeled token secret is rejected",
			labels:      nil,
			wantMessage: constants.LabelOpenBaoCluster,
		},
		{
			name: "wrong cluster label is rejected",
			labels: map[string]string{
				constants.LabelOpenBaoCluster:           "other",
				constants.LabelOpenBaoCredentialPurpose: constants.LabelValueCredentialPurposeRestoreToken,
			},
			wantMessage: `openbao.org/cluster="demo"`,
		},
		{
			name: "wrong credential purpose is rejected",
			labels: map[string]string{
				constants.LabelOpenBaoCluster:           "demo",
				constants.LabelOpenBaoCredentialPurpose: "backup-token",
			},
			wantMessage: `openbao.org/credential-purpose="restore-token"`,
		},
		{
			name: "labeled restore token secret is accepted",
			labels: map[string]string{
				constants.LabelOpenBaoCluster:           "demo",
				constants.LabelOpenBaoCredentialPurpose: constants.LabelValueCredentialPurposeRestoreToken,
			},
			wantReady: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "restore-token",
					Namespace: "default",
					Labels:    tt.labels,
				},
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

			readiness, err := EvaluateRestoreReadiness(context.Background(), reader, restore, cluster)
			if err != nil {
				t.Fatalf("EvaluateRestoreReadiness() error = %v", err)
			}

			if tt.wantReady {
				if readiness.Status != metav1.ConditionTrue {
					t.Fatalf("readiness = %#v, want true", readiness)
				}
				return
			}

			if readiness.Status != metav1.ConditionFalse || readiness.Reason != constants.ReasonTokenSecretInvalid {
				t.Fatalf("readiness = %#v, want false/%s", readiness, constants.ReasonTokenSecretInvalid)
			}
			if !strings.Contains(readiness.Message, tt.wantMessage) {
				t.Fatalf("message = %q, want %q", readiness.Message, tt.wantMessage)
			}
		})
	}
}

func TestEvaluateRestoreReadiness_IgnoresTokenSecretRefWhenJWTAuthConfigured(t *testing.T) {
	scheme := testReadinessScheme(t)
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
		},
	}
	restore := &openbaov1alpha1.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-restore",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoRestoreSpec{
			Cluster:     "demo",
			JWTAuthRole: "restore-role",
			Source: openbaov1alpha1.RestoreSource{
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "backups",
				},
			},
			TokenSecretRef: &corev1.LocalObjectReference{Name: "missing-token"},
		},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()

	readiness, err := EvaluateRestoreReadiness(context.Background(), reader, restore, cluster)
	if err != nil {
		t.Fatalf("EvaluateRestoreReadiness() error = %v", err)
	}
	if readiness.Status != metav1.ConditionTrue {
		t.Fatalf("readiness = %#v, want true", readiness)
	}
}
