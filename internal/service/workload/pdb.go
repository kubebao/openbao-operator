package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// ensurePodDisruptionBudget creates or updates a PodDisruptionBudget for the OpenBaoCluster.
// This prevents Kubernetes from evicting too many pods simultaneously during node drains
// or cluster upgrades, protecting Raft quorum.
//
// SECURITY: Without a PDB, voluntary disruptions (node drains, cluster autoscaler)
// could evict all pods simultaneously, causing quorum loss and potential data loss.
func (m *Manager) ensurePodDisruptionBudget(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) error {
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return nil
	}

	pdbName := pdbName(cluster)

	// Skip PDB for clusters with < 3 replicas.
	// Raft with 2 nodes has no failure tolerance (quorum = 2/2), and maxUnavailable=1 would break it.
	// Hardened profile HA enforcement (replicas >= 3) is handled by ValidatingAdmissionPolicy.
	if cluster.Spec.Replicas < 3 {
		logger.V(1).Info("Skipping PDB: replicas < 3 does not support maxUnavailable=1 without breaking Raft quorum",
			"replicas", cluster.Spec.Replicas)
		return nil
	}

	// maxUnavailable = 1 ensures at least N-1 pods remain available during disruptions.
	// For a 3-replica cluster, this means 2 pods must remain available (Raft quorum).
	// For a 5-replica cluster, 4 pods remain available (well above Raft quorum of 3).
	maxUnavailable := intstr.FromInt(1)

	// SECURITY: PDB selector must exclude backup/restore/upgrade Job pods.
	// Jobs don't support the scale subresource that PDBs require for calculating
	// expected pod counts, causing errors like "jobs.batch does not implement
	// the scale subresource".
	pdb := &policyv1.PodDisruptionBudget{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "policy/v1",
			Kind:       "PodDisruptionBudget",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pdbName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &maxUnavailable,
			Selector: &metav1.LabelSelector{
				MatchLabels: resourceidentity.VoterPodSelectorLabels(cluster),
				// Exclude Job pods (backup, restore, upgrade-snapshot) which don't
				// support the scale subresource required by PDBs.
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      constants.LabelOpenBaoComponent,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"backup", "restore", "upgrade", "upgrade-snapshot", "validation-hook", "post-switch-validation-hook"},
					},
				},
			},
		},
	}

	if err := resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, pdb); err != nil {
		return fmt.Errorf("failed to apply PodDisruptionBudget %s/%s: %w", cluster.Namespace, pdbName, err)
	}

	logger.V(1).Info("PodDisruptionBudget reconciled", "name", pdbName)
	return nil
}

// pdbName returns the name of the PodDisruptionBudget for the cluster.
func pdbName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + "-pdb"
}
