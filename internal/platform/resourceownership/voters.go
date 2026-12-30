package resourceownership

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

var (
	// ErrMultipleVoterSets blocks adoption when no routing decision identifies a single pool.
	ErrMultipleVoterSets = errors.New("cannot identify one serving pool from multiple voter StatefulSets")
	// ErrIncompleteVoterSets prevents adoption from a partial list.
	ErrIncompleteVoterSets = errors.New("incomplete voter StatefulSet list")
)

// SoleVoterSet returns the only possible voter publication, if one exists.
// A list filtered by the current revision could conceal a second pool. Each
// caller must still check ownership and the expected publication.
func SoleVoterSet(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	var sets appsv1.StatefulSetList
	if err := reader.List(ctx, &sets, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))); err != nil {
		return nil, fmt.Errorf("list voter StatefulSets: %w", err)
	}
	if sets.Continue != "" || ptr.Deref(sets.RemainingItemCount, 0) != 0 {
		return nil, ErrIncompleteVoterSets
	}
	var only *appsv1.StatefulSet
	for i := range sets.Items {
		set := &sets.Items[i]
		if set.Name == resourceidentity.ReadReplicaStatefulSetName(cluster) {
			continue
		}
		if only != nil {
			return nil, ErrMultipleVoterSets
		}
		only = set
	}
	return only, nil
}

// IsVoterSet verifies the owner, pool, and revision before adoption or observation.
// An installation from before reader pools can lack the voter role label.
func IsVoterSet(cluster *api.OpenBaoCluster, set *appsv1.StatefulSet) bool {
	return voterIdentity(cluster, set) && HasOwnerUIDAnnotation(set, cluster)
}

func voterIdentity(cluster *api.OpenBaoCluster, set *appsv1.StatefulSet) bool {
	if set == nil || cluster == nil {
		return false
	}
	labels := set.Spec.Template.Labels
	pool := labels[constants.LabelOpenBaoWorkloadPool]
	return set.UID != "" && set.ResourceVersion != "" && set.DeletionTimestamp == nil &&
		(pool == "" || pool == constants.LabelValueOpenBaoWorkloadPoolVoter) &&
		set.Name != resourceidentity.ReadReplicaStatefulSetName(cluster) &&
		set.Name == resourceidentity.VoterStatefulSetName(cluster, labels[constants.LabelOpenBaoRevision]) &&
		HasExactControllerOwnerReference(set, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// A previous controller could create the original RollingUpdate set before
// owner annotations existed. Only version registration can use its exact
// reference before workload reconciliation adds the annotation.
func originalRollingRegistration(c *api.OpenBaoCluster, s *appsv1.StatefulSet) bool {
	_, marked := s.Annotations[constants.AnnotationOpenBaoOwnerUID]
	status := &c.Status
	return status.Initialized && status.CurrentVersion == "" && status.BlueGreen == nil && status.ServingVoters() == nil &&
		status.AcceptedUpgradeStrategy == "" && s.Name == c.Name && s.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType && !marked
}

// DiscoverVoters verifies a sole publication before a legacy cluster can
// record its serving identity. Pod labels alone cannot prove ownership.
func DiscoverVoters(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	set, err := SoleVoterSet(ctx, reader, cluster)
	if err != nil || set == nil {
		return nil, err
	}
	if !voterIdentity(cluster, set) || (!HasOwnerUIDAnnotation(set, cluster) && !originalRollingRegistration(cluster, set)) {
		return nil, fmt.Errorf("cannot adopt unverified voter StatefulSet %s", set.Name)
	}
	if bg := cluster.Status.BlueGreen; bg != nil && bg.GreenRevision != "" && bg.GreenRevision == set.Spec.Template.Labels[constants.LabelOpenBaoRevision] {
		return nil, fmt.Errorf("cannot adopt candidate StatefulSet %s as the serving pool", set.Name)
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))); err != nil {
		return nil, fmt.Errorf("list Pods for voter adoption: %w", err)
	}
	if pods.Continue != "" || ptr.Deref(pods.RemainingItemCount, 0) != 0 {
		return nil, fmt.Errorf("incomplete Pod list for voter StatefulSet %s", set.Name)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp == nil && IsStatefulSetPod(pod, set) {
			return set, nil
		}
	}
	if !cluster.Status.Initialized && cluster.Status.CurrentVersion == "" && set.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return set, nil
	}
	return nil, fmt.Errorf("no owned Pods confirm voter StatefulSet %s", set.Name)
}
