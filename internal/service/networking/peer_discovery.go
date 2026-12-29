package networking

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RepairDiscovery restores a missing governing Service for an existing voter
// pool. Only normal reconciliation can change an existing Service.
func (m *Manager) RepairDiscovery(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.UID == "" || !cluster.DeletionTimestamp.IsZero() {
		return nil
	}
	service := headlessService(cluster)
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(service), &corev1.Service{}); !apierrors.IsNotFound(err) {
		return err
	}
	revision := portworkload.ResolveVoterTopology(cluster).BlueRevision
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.VoterStatefulSetName(cluster, revision)}
	voters := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, key, voters); err != nil {
		return client.IgnoreNotFound(err)
	}
	if voters.Spec.ServiceName != service.Name || !voters.DeletionTimestamp.IsZero() ||
		!resourceownership.HasManagedControllerOwnerProof(voters, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil
	}
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != cluster.UID || !current.DeletionTimestamp.IsZero() || !current.Status.Initialized {
		return nil
	}
	if err := resourceapply.PrepareOwned(service, current, m.scheme); err != nil {
		return err
	}
	if err := m.client.Create(ctx, service); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create Service %s: %w", service.Name, err)
	}
	return nil
}
