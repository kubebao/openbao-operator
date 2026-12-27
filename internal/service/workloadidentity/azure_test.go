package workloadidentity

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestAzureBackupReadinessSelectsStorageIndependently(t *testing.T) {
	const key = "c3ludGhldGlj"
	const connection = "AccountName=writer;AccountKey=" + key
	scheme := testReadinessScheme(t)
	for _, tc := range []struct {
		name, connection, key, declaration, method string
		development                                bool
	}{
		{"empty", "", "", "", "", false},
		{"whitespace", "  ", "\n", "", "", false},
		{"CA only", "", "", "empty metadata", "", false},
		{"pod labels with CA", "", "", "labels", "workloadIdentity", false},
		{"service account annotations with CA", "", "", "annotations", "workloadIdentity", false},
		{"no Secret", "", "", "labels only", "workloadIdentity", false},
		{"connection first", connection, "invalid!", "annotations", "connectionString-key", false},
		{"key first", "", key, "labels", "accountKey", false},
		{"invalid connection", "invalid!", key, "labels", "", false},
		{"invalid key", "", "invalid!", "labels", "", false},
		{"Development default", "", "", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "tests"},
				Data: map[string][]byte{"connectionString": []byte(tc.connection), "accountKey": []byte(tc.key)}}
			if tc.declaration != "" {
				storage.Data["caCert"] = []byte("trust-only")
			}
			token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "login", Namespace: "tests"}}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(storage, token).Build()
			target := api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
				Azure:                &api.AzureTargetConfig{StorageAccount: "writer"},
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: storage.Name}}
			switch tc.declaration {
			case "labels", "labels only":
				target.WorkloadIdentity = &api.WorkloadIdentityConfig{PodLabels: map[string]string{"identity": "writer"}}
				if tc.declaration == "labels only" {
					target.CredentialsSecretRef = nil
				}
			case "annotations":
				target.WorkloadIdentity = &api.WorkloadIdentityConfig{ServiceAccountAnnotations: map[string]string{"client": "writer"}}
			case "empty metadata":
				target.WorkloadIdentity = &api.WorkloadIdentityConfig{}
			}
			cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: storage.Namespace}}
			cluster.Spec.Profile = api.ProfileHardened
			if tc.development {
				cluster.Spec.Profile = api.ProfileDevelopment
			}
			cluster.Spec.Network = &api.NetworkConfig{EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()}}
			cluster.Spec.Backup = &api.BackupSchedule{Target: target, TokenSecretRef: &corev1.LocalObjectReference{Name: token.Name}}
			for _, role := range []string{"", "backup"} {
				cluster.Spec.Backup.JWTAuthRole = role
				ready, err := EvaluateBackupReadiness(t.Context(), reader, cluster)
				require.NoError(t, err)
				require.NotContains(t, ready.Message, key)
				require.NotContains(t, ready.Message, "invalid!")
				if tc.method == "" && !tc.development {
					require.Equal(t, metav1.ConditionFalse, ready.Status)
					require.Equal(t, constants.ReasonCredentialsSecretInvalid, ready.Reason)
					require.Empty(t, ready.AzureIdentity)
					continue
				}
				require.Equal(t, metav1.ConditionTrue, ready.Status, ready.Message)
				if tc.development {
					require.Empty(t, ready.AzureIdentity)
				} else {
					require.Contains(t, ready.Message, tc.method)
					require.Regexp(t, "^"+tc.method+":", ready.AzureIdentity)
				}
			}
		})
	}
}
