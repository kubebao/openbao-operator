package backup

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

// EnsureJobAccess provisions the backup identity before granting Pod discovery.
func (m *Manager) EnsureJobAccess(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := m.ensureServiceAccount(ctx, cluster); err != nil {
		return fmt.Errorf("failed to ensure backup ServiceAccount: %w", err)
	}
	if err := m.ensureRBAC(ctx, cluster); err != nil {
		return fmt.Errorf("failed to ensure backup RBAC: %w", err)
	}
	return nil
}

// ensureServiceAccount creates or updates the ServiceAccount for backup/snapshot Jobs.
func (m *Manager) ensureServiceAccount(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	saName := backupServiceAccountName(cluster)
	sa := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        saName,
			Namespace:   cluster.Namespace,
			Labels:      backupServiceAccountLabels(cluster),
			Annotations: workloadidentity.ServiceAccountAnnotations(cluster.Spec.Backup.Target),
		},
	}

	if err := resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, sa); err != nil {
		return fmt.Errorf("failed to ensure backup ServiceAccount %s/%s: %w", cluster.Namespace, saName, err)
	}

	return nil
}

// ensureRBAC creates or updates the Role/RoleBinding required by backup Jobs for pod discovery.
func (m *Manager) ensureRBAC(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	saName := backupServiceAccountName(cluster)
	roleName := saName + "-role"
	roleBindingName := saName + "-rolebinding"
	resourceLabels := backupLabels(cluster)

	role := &rbacv1.Role{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Role",
			APIVersion: "rbac.authorization.k8s.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: cluster.Namespace,
			Labels:    resourceLabels,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get", "list", "watch"},
			},
		},
	}

	if err := resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, role); err != nil {
		return fmt.Errorf("failed to ensure Role %s/%s: %w", cluster.Namespace, roleName, err)
	}

	roleBinding := &rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleBinding",
			APIVersion: "rbac.authorization.k8s.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleBindingName,
			Namespace: cluster.Namespace,
			Labels:    resourceLabels,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     roleName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      saName,
				Namespace: cluster.Namespace,
			},
		},
	}

	if err := resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, roleBinding); err != nil {
		return fmt.Errorf("failed to ensure RoleBinding %s/%s: %w", cluster.Namespace, roleBindingName, err)
	}

	return nil
}

// backupLabels returns the labels for backup resources.
func backupLabels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	return map[string]string{
		constants.LabelAppName:          constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: ComponentBackup,
	}
}

func backupServiceAccountLabels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	labels := backupLabels(cluster)
	labels[constants.LabelOpenBaoServiceAccountRole] = constants.ServiceAccountRoleBackup
	return labels
}

// backupServiceAccountName returns the name for the backup ServiceAccount.
func backupServiceAccountName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + constants.SuffixBackupServiceAccount
}
