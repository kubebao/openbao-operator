//go:build integration

package integration

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/provisioner"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestRestoreWaitsForTenantSecretAccess(t *testing.T) {
	request, step := restoreWaitingForSecretGrant(t)
	grants, err := provisioner.NewManager(newImpersonatedClient(t, provisionerUsername), logr.Discard())
	require.NoError(t, err)
	require.NoError(t, grants.EnsureTenantSecretRBAC(ctx, request.Namespace))
	waitForResourceAuthorization(t, controllerUsername, request.Namespace, "", "secrets", request.Spec.Source.Target.CredentialsSecretRef.Name, "get")
	require.NoError(t, step())
	require.NoError(t, step())
	created := getRestoreModelRequest(t, request.Namespace, request.Name)
	require.Equal(t, request.UID, created.UID)
	require.NotNil(t, created.Status.Execution)
	require.Equal(t, api.RestoreExecutionStageCreated, created.Status.Execution.Stage)
	assertRestoreModelJobCount(t, request.Namespace, request.Name, 1)
}

func TestRestoreCancellationWhileWaitingForTenantSecretAccess(t *testing.T) {
	request, step := restoreWaitingForSecretGrant(t)
	require.NoError(t, k8sClient.Delete(ctx, request))
	require.NoError(t, step())
	target := getRestoreModelCluster(t, request.Namespace, request.Spec.Cluster)
	require.Nil(t, target.Status.OperationLock)
	require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
	assertRestoreModelJobAbsent(t, request.Namespace, request.Name)
}

func restoreWaitingForSecretGrant(t *testing.T) (*api.OpenBaoRestore, func() error) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", testDefaultOperatorNS)
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", testControllerSAName)
	ensureDefaultAdmissionPoliciesApplied(t)
	ensureProvisionerRBACApplied(t)
	namespace := newTestNamespace(t)
	sa := provisioner.OperatorServiceAccount{Namespace: testDefaultOperatorNS, Name: testControllerSAName}
	setup := newPrivilegedImpersonatedClient(t, provisionerUsername)
	require.NoError(t, setup.Create(ctx, provisioner.GenerateTenantRole(namespace)))
	require.NoError(t, setup.Create(ctx, provisioner.GenerateTenantRoleBinding(namespace, sa)))
	waitForResourceAuthorization(t, controllerUsername, namespace, "kubebao.org", "openbaorestores", "", "get")

	cluster := createRestoreModelCluster(t, namespace)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot-reader", Namespace: namespace},
		StringData: map[string]string{"accessKeyId": "fixture", "secretAccessKey": "fixture"},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))
	request := &api.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-access", Namespace: namespace},
		Spec: api.OpenBaoRestoreSpec{
			Cluster: cluster.Name, Image: "openbao-backup:dev", JWTAuthRole: "restore-role",
			Source: api.RestoreSource{Key: "snapshot", Target: api.BackupTarget{
				Endpoint: "https://storage.example", Bucket: testBackupBucket,
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: secret.Name},
			}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, request))

	// Reconcile the restore before the provisioner processes its watch event.
	controller := newImpersonatedClient(t, controllerUsername)
	manager := restore.NewManager(controller, k8sScheme, nil, nil, "")
	step := func() error {
		_, err := manager.Reconcile(ctx, logr.Discard(), getRestoreModelRequest(t, namespace, request.Name))
		return err
	}
	require.NoError(t, step())
	require.True(t, apierrors.IsForbidden(controller.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})))
	err := step()
	require.True(t, apierrors.IsForbidden(err), "expected a retry for the missing Secret grant, got %v", err)
	pending := getRestoreModelRequest(t, namespace, request.Name)
	require.Equal(t, api.RestorePhaseValidating, pending.Status.Phase)
	require.Nil(t, pending.Status.Execution)
	target := getRestoreModelCluster(t, namespace, cluster.Name)
	require.NotNil(t, target.Status.OperationLock)
	require.Equal(t, constants.ControllerNameOpenBaoRestore+"/"+request.Name, target.Status.OperationLock.Holder)
	require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
	assertRestoreModelJobAbsent(t, namespace, request.Name)
	return pending, step
}

func TestRestoreTenantSecretRBAC_WithWorkloadIdentityUnseal(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "openbao-operator-system")
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", "openbao-operator-controller")
	ensureDefaultAdmissionPoliciesApplied(t)
	ensureProvisionerRBACApplied(t)
	namespace := newTestNamespace(t)
	setRestoreDestinationApproval(t, namespace, "true")

	cluster := newMinimalClusterObj(namespace, "existing")
	cluster.Spec.Unseal = &api.UnsealConfig{
		Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "existing-seal"},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	request := newFreshRestoreRequest(namespace, "identity-target")
	request.Spec.Source.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "snapshot-creds"}
	template := request.Spec.ClusterTemplate
	template.Unseal = api.UnsealConfig{Type: "azurekeyvault", AzureKeyVault: &api.AzureKeyVaultSealConfig{
		VaultName: "recovery", KeyName: "snapshot-key", AuthMethod: "workload_identity",
	}}
	template.Plugins = []api.Plugin{{Type: "kms", Name: "azurekeyvault", Image: "registry.example.com/azure-kms:v1"}}
	template.ServiceAccount = &api.ServiceAccountConfig{
		Annotations: map[string]string{"azure.workload.identity/client-id": "00000000-0000-0000-0000-000000000001"},
	}
	template.PodMetadata = &api.PodMetadataConfig{Labels: map[string]string{"azure.workload.identity/use": "true"}}
	template.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry-creds"}}
	require.NoError(t, k8sClient.Create(ctx, request))

	// Reload the admitted request so the provisioner sees the stored API shape.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
	require.Nil(t, request.Spec.ClusterTemplate.Unseal.CredentialsSecretRef)
	manager, err := provisioner.NewManager(newImpersonatedClient(t, provisionerUsername), logr.Discard())
	require.NoError(t, err)
	require.NoError(t, manager.EnsureTenantSecretRBAC(ctx, namespace))
	// A second reconciliation must preserve both clusters' allowlists.
	require.NoError(t, manager.EnsureTenantSecretRBAC(ctx, namespace))

	reader := &rbacv1.Role{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{
		Namespace: namespace, Name: provisioner.TenantSecretsReaderRoleName,
	}, reader))
	require.Equal(t, []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"},
		ResourceNames: []string{"existing-seal", "registry-creds", "snapshot-creds"},
	}}, reader.Rules)
	writer := &rbacv1.Role{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{
		Namespace: namespace, Name: provisioner.TenantSecretsWriterRoleName,
	}, writer))
	require.Len(t, writer.Rules, 2)
	require.Contains(t, writer.Rules[1].ResourceNames, cluster.Name+constants.SuffixTLSServer)
	for roleName, bindingName := range map[string]string{
		provisioner.TenantSecretsReaderRoleName: provisioner.TenantSecretsReaderRoleBindingName,
		provisioner.TenantSecretsWriterRoleName: provisioner.TenantSecretsWriterRoleBindingName,
	} {
		binding := &rbacv1.RoleBinding{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: bindingName}, binding))
		require.Equal(t, roleName, binding.RoleRef.Name)
		require.Equal(t, []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: "openbao-operator-controller", Namespace: "openbao-operator-system",
		}}, binding.Subjects)
	}
}
