package backup

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestEnsureBackupServiceAccount_WithWorkloadIdentityAnnotations(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	cluster.Spec.Backup.Target.WorkloadIdentity = &openbaov1alpha1.WorkloadIdentityConfig{
		ServiceAccountAnnotations: map[string]string{
			"eks.amazonaws.com/role-arn": "arn:aws:iam::123456789012:role/openbao-backup",
		},
	}

	c := newTestClient(t, cluster)
	err := newBackupManager(c).ensureServiceAccount(t.Context(), cluster)
	require.NoError(t, err)

	var sa corev1.ServiceAccount
	err = c.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      backupServiceAccountName(cluster),
	}, &sa)
	require.NoError(t, err)
	require.Equal(t, "arn:aws:iam::123456789012:role/openbao-backup", sa.Annotations["eks.amazonaws.com/role-arn"])
	require.Equal(t, "backup", sa.Labels["openbao.org/service-account-role"])
}

func TestEnsureJobAccess(t *testing.T) {
	cluster := newTestClusterWithBackup("test-cluster", "default")
	sa := backupServiceAccountName(cluster)
	role, binding := sa+"-role", sa+"-rolebinding"
	for _, tc := range []struct {
		name, failAt, wantErr string
		wantWrites            []string
	}{
		{"account", sa, "failed to ensure backup ServiceAccount", []string{sa}},
		{"role", role, "failed to ensure backup RBAC", []string{sa, role}},
		{"binding", binding, "failed to ensure backup RBAC", []string{sa, role, binding}},
		{"ready", "", "", []string{sa, role, binding}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes []string
			failure := errors.New("write failed")
			c := interceptor.NewClient(newTestClient(t, cluster), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					writes = append(writes, obj.GetName())
					if obj.GetName() == tc.failAt {
						return failure
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			err := newBackupManager(c).EnsureJobAccess(t.Context(), cluster)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, failure)
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, tc.wantWrites, writes)
		})
	}
}
