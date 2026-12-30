package networking

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func (m *Manager) ensureNetworkPolicies(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) error {
	policies, err := m.resolvePolicies(ctx, logger, cluster, nil)
	if err != nil {
		return err
	}
	expected := []*netv1.NetworkPolicy{policies.workload, policies.jobs}
	for _, policy := range expected {
		live, err := m.observePolicy(ctx, cluster, policy.Name)
		if err != nil {
			return err
		}
		if policyMatches(live, policy) {
			continue
		}
		if err := m.applyResource(ctx, policy.DeepCopy(), cluster); err != nil {
			return fmt.Errorf("ensure NetworkPolicy %s: %w", client.ObjectKeyFromObject(policy), err)
		}
	}
	if err := m.ensureCiliumAPIServerPolicy(ctx, logger, cluster); err != nil {
		return err
	}
	// Reobserve both objects after publication. An admission change or partial
	// write cannot establish the permissions used by a later repair.
	for _, policy := range expected {
		if err := m.verifyPolicy(ctx, cluster, policy); err != nil {
			return err
		}
	}
	cluster.Status.SetInstalledNetworkGrants(policies.grants)
	return nil
}

func (m *Manager) verifyPolicy(ctx context.Context, cluster *api.OpenBaoCluster, expected *netv1.NetworkPolicy) error {
	live, err := m.observePolicy(ctx, cluster, expected.Name)
	if err != nil {
		return err
	}
	if !policyMatches(live, expected) {
		return fmt.Errorf("NetworkPolicy %s is missing or does not match the published rules", client.ObjectKeyFromObject(expected))
	}
	return nil
}

func policyMatches(live, expected *netv1.NetworkPolicy) bool {
	return live != nil && labels.SelectorFromSet(expected.Labels).Matches(labels.Set(live.Labels)) &&
		equality.Semantic.DeepEqual(live.Spec, expected.Spec)
}

func (m *Manager) observePolicy(ctx context.Context, cluster *api.OpenBaoCluster, name string) (*netv1.NetworkPolicy, error) {
	policy := &netv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	if err := m.reader.Get(ctx, key, policy); err != nil {
		return nil, client.IgnoreNotFound(fmt.Errorf("observe NetworkPolicy %s: %w", key, err))
	}
	if policy.DeletionTimestamp != nil || !resourceownership.HasManagedControllerOwnerProof(policy, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, fmt.Errorf("NetworkPolicy %s is terminating or lacks managed ownership", key)
	}
	return policy, nil
}

func (m *Manager) resolvePolicies(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, installed []string) (networkPolicies, error) {
	info, err := m.policyAPIServer(ctx, logger, cluster)
	if err != nil {
		return networkPolicies{}, err
	}
	return buildNetworkPolicies(cluster, info, m.operatorNamespace, installed)
}

func (m *Manager) policyAPIServer(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) (*apiServerInfo, error) {
	info, err := m.detectAPIServerInfo(ctx, logger, cluster)
	if err == nil && info != nil && (info.ServiceNetworkCIDR != "" || len(info.EndpointIPs) != 0) {
		return info, nil
	}
	msg := "OpenBao NetworkPolicy requires explicit Kubernetes API egress targets. Configure spec.network.apiServerCIDR. " +
		"If your CNI enforces egress on post-DNAT traffic, also configure spec.network.apiServerEndpointIPs with the control-plane endpoint IPs. " +
		"On Cilium, configure spec.network.apiServerEgress with mode Cilium and the API backend port"
	if err != nil {
		return nil, operatorerrors.WrapPermanentConfig(fmt.Errorf("%w: %s: %w", ErrAPIServerNetworkConfigurationInvalid, msg, err))
	}
	return nil, operatorerrors.WrapPermanentConfig(fmt.Errorf("%w: %s", ErrAPIServerNetworkConfigurationInvalid, msg))
}
