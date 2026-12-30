package networking

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RepairInstallation restores missing peer discovery and isolation for an
// established installation. It can finish a committed Service cutover.
// Only ordinary reconciliation can publish new routes or grants.
func (m *Manager) RepairInstallation(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) error {
	if !portworkload.RepairAllowed(cluster) {
		return nil
	}
	service := headlessService(cluster)
	readErr := m.reader.Get(ctx, client.ObjectKeyFromObject(service), &corev1.Service{})
	missingService := apierrors.IsNotFound(readErr)
	missing, policyErr := m.missingPolicies(ctx, cluster)
	failures := errors.Join(client.IgnoreNotFound(readErr), policyErr)
	cutover := committedSwitch(cluster)
	if !missingService && len(missing) == 0 && !cutover {
		return failures
	}
	voters, err := m.discoveryVoters(ctx, cluster)
	if err != nil || voters == nil {
		return errors.Join(failures, err)
	}
	if cutover {
		for _, service := range portworkload.RevisionServices(cluster) {
			if service.Required {
				failures = errors.Join(failures, m.repairCutover(ctx, cluster, voters, service.Name))
			}
		}
	}
	if missingService {
		failures = errors.Join(failures, m.repairDiscovery(ctx, cluster, voters, service))
	}
	if len(missing) == 0 {
		return failures
	}
	grants := cluster.Status.InstalledNetworkGrants()
	if err := validateInstalledGrants(grants); err != nil {
		return errors.Join(failures, err)
	}
	policies, err := m.resolvePolicies(ctx, logger, cluster, grants)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, policy := range []*netv1.NetworkPolicy{policies.workload, policies.jobs} {
		if slices.Contains(missing, policy.Name) {
			failures = errors.Join(failures, m.restorePolicy(ctx, cluster, voters, policy))
		}
	}
	return failures
}

// A failed read cannot establish absence. Check both policies independently
// so a problem with one does not prevent repair of the other.
func (m *Manager) missingPolicies(ctx context.Context, c *api.OpenBaoCluster) ([]string, error) {
	if c.Annotations[constants.AnnotationRestoreOrigin] != "" {
		return nil, nil
	}
	var missing []string
	var failures error
	for _, name := range []string{networkPolicyName(c), jobNetworkPolicyName(c)} {
		live, err := m.observePolicy(ctx, c, name)
		if err != nil {
			failures = errors.Join(failures, err)
		} else if live == nil {
			missing = append(missing, name)
		}
	}
	// We can detect a collision before adoption, but only a verified
	// publication establishes which routes we may recreate.
	if len(c.Status.InstalledNetworkGrants()) == 0 {
		return nil, failures
	}
	return missing, failures
}

func (m *Manager) discoveryVoters(ctx context.Context, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	topology := portworkload.RecordedVoterTopology(cluster)
	name := resourceidentity.VoterStatefulSetName(cluster, topology.ActiveRevision)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	voters := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, key, voters); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !portworkload.InstalledPool(cluster, voters, constants.LabelValueOpenBaoWorkloadPoolVoter) {
		return nil, nil
	}
	return voters, nil
}

func (m *Manager) repairDiscovery(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, service *corev1.Service) error {
	key := client.ObjectKeyFromObject(service)
	attempted, err := m.createForVoters(ctx, cluster, voters, service.DeepCopy())
	if !attempted || err == nil {
		return err
	}
	if !apierrors.IsAlreadyExists(err) && !operatorerrors.IsInterruptedResponse(err) {
		return fmt.Errorf("repair governing Service %s: %w", key, err)
	}
	live := &corev1.Service{}
	if readErr := m.reader.Get(ctx, key, live); readErr != nil {
		return errors.Join(err, readErr)
	}
	if live.DeletionTimestamp != nil || !resourceownership.HasManagedControllerOwnerProof(live, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) ||
		live.Spec.ClusterIP != corev1.ClusterIPNone || !live.Spec.PublishNotReadyAddresses || !maps.Equal(live.Spec.Selector, service.Spec.Selector) {
		return fmt.Errorf("cannot verify governing Service %s after create: %w", key, err)
	}
	return nil
}

func (m *Manager) restorePolicy(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, policy *netv1.NetworkPolicy) error {
	attempted, err := m.createForVoters(ctx, cluster, voters, policy.DeepCopy())
	if !attempted {
		return err
	}
	if err != nil && !apierrors.IsAlreadyExists(err) && !operatorerrors.IsInterruptedResponse(err) {
		return fmt.Errorf("repair NetworkPolicy %s: %w", policy.Name, err)
	}
	if readErr := m.verifyPolicy(ctx, cluster, policy); readErr != nil {
		return errors.Join(err, readErr)
	}
	return nil
}

// Recheck both the workload and cluster after any slow discovery reads and
// before each repair. A stale snapshot waits for a new observation.
func (m *Manager) repairTarget(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet) (*api.OpenBaoCluster, error) {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(voters), live); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if live.UID != voters.UID || live.ResourceVersion != voters.ResourceVersion {
		return nil, nil
	}
	current := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !portworkload.RepairAllowed(current) || current.UID != cluster.UID || current.Generation != cluster.Generation ||
		portworkload.RecordedVoterTopology(current) != portworkload.RecordedVoterTopology(cluster) ||
		current.Annotations[constants.AnnotationRestoreOrigin] != cluster.Annotations[constants.AnnotationRestoreOrigin] {
		return nil, nil
	}
	if !portworkload.InstalledPool(current, live, constants.LabelValueOpenBaoWorkloadPoolVoter) {
		return nil, nil
	}
	return current, nil
}

func (m *Manager) createForVoters(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, obj client.Object) (bool, error) {
	current, err := m.repairTarget(ctx, cluster, voters)
	if err != nil || current == nil {
		return false, err
	}
	if _, policy := obj.(*netv1.NetworkPolicy); policy &&
		!slices.Equal(current.Status.InstalledNetworkGrants(), cluster.Status.InstalledNetworkGrants()) {
		return false, nil
	}
	if err := resourceapply.PrepareOwned(obj, current, m.scheme); err != nil {
		return false, err
	}
	return true, m.client.Create(ctx, obj, client.FieldOwner(constants.FieldOwnerOpenBaoOperator))
}
