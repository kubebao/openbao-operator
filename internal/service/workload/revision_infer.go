package workload

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// InitialBluePool identifies a bootstrap publication before Lifecycle has
// recorded its revision. An edited spec cannot identify the original set.
// Never choose between two voter pools on the basis of readiness alone.
func InitialBluePool(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, *openbaov1alpha1.BlueGreenStatus, error) {
	only, err := initialVoterSet(ctx, reader, cluster)
	if err != nil || only == nil {
		return nil, nil, err
	}
	blue := initialBlueStatus(cluster, only)
	if blue == nil {
		return nil, nil, nil
	}
	return only, blue, nil
}

func initialBlueStatus(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet) *openbaov1alpha1.BlueGreenStatus {
	if set.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return nil
	}
	revision, image := ownedStatefulSetRevision(cluster, set)
	if revision == "" {
		return nil
	}
	return &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: revision, BlueImage: image}
}

var (
	errMultipleVoterSets   = errors.New("cannot register the initial version with multiple voter StatefulSets")
	errIncompleteVoterSets = errors.New("incomplete bootstrap voter StatefulSet list")
)

func initialVoterSet(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	var sets appsv1.StatefulSetList
	if err := reader.List(ctx, &sets, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))); err != nil {
		return nil, fmt.Errorf("list bootstrap voter StatefulSets: %w", err)
	}
	if sets.Continue != "" || ptr.Deref(sets.RemainingItemCount, 0) != 0 {
		return nil, errIncompleteVoterSets
	}
	var only *appsv1.StatefulSet
	for i := range sets.Items {
		set := &sets.Items[i]
		if set.Name == resourceidentity.ReadReplicaStatefulSetName(cluster) {
			continue
		}
		if only != nil {
			return nil, errMultipleVoterSets
		}
		only = set
	}
	return only, nil
}

// InferActiveRevisionFromPods attempts to infer the currently running revision for a cluster
// from Pods controlled by verified StatefulSets. It looks up the revision and image
// in the owning StatefulSet. After an idle handoff, the retained voters
// can still run the previous image recorded on that StatefulSet.
func InferActiveRevisionFromPods(ctx context.Context, c client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (string, string, error) {
	if c == nil {
		return "", "", fmt.Errorf("client is required")
	}
	if cluster == nil {
		return "", "", fmt.Errorf("cluster is required")
	}

	// After registration the recorded selector is authoritative, even if a
	// previous or candidate pool has more Ready Pods.
	if pool := cluster.Status.ServingVoters(); pool != nil {
		return observedServingImage(ctx, c, cluster, pool.Revision)
	}

	namespace, labels := client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, namespace, labels); err != nil {
		return "", "", fmt.Errorf("failed to list pods for revision inference: %w", err)
	}
	if len(pods.Items) == 0 {
		return "", "", nil
	}

	sets := &appsv1.StatefulSetList{}
	if err := c.List(ctx, sets, namespace, labels); err != nil {
		return "", "", fmt.Errorf("failed to list StatefulSets for revision inference: %w", err)
	}

	type candidate struct {
		set   *appsv1.StatefulSet
		rev   string
		ready int
		total int
		image string
	}
	bySet := make(map[string]*candidate, len(sets.Items))
	for i := range sets.Items {
		set := &sets.Items[i]
		if rev, image := ownedStatefulSetRevision(cluster, set); rev != "" {
			bySet[set.Name] = &candidate{set: set, rev: rev, image: image}
		}
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		if pod.DeletionTimestamp != nil || owner == nil {
			continue
		}
		entry := bySet[owner.Name]
		if entry == nil || !resourceownership.IsStatefulSetPod(pod, entry.set) {
			continue
		}
		entry.total++
		if pod.Status.Phase == corev1.PodRunning && portworkload.PodReady(pod) {
			entry.ready++
		}
	}

	candidates := make([]*candidate, 0, len(bySet))
	for _, entry := range bySet {
		if entry.total > 0 {
			entry.image = inferredBlueImageReference(cluster, entry.set, pods.Items, entry.image)
			candidates = append(candidates, entry)
		}
	}
	if len(candidates) == 0 {
		return "", "", nil
	}

	// currentVersion and BlueImage can be stale during recovery. Use them only
	// to break ties between candidates with the same observed Pod counts.
	expectedFromCurrentVersion := ""
	if cluster.Status.CurrentVersion != "" &&
		cluster.Spec.Version != "" &&
		cluster.Status.CurrentVersion != cluster.Spec.Version {
		// During an upgrade, CurrentVersion reflects the active ("Blue") cluster.
		expectedFromCurrentVersion = constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
	}
	blueHint := ""
	if cluster.Status.BlueGreen != nil {
		blueHint = cluster.Status.BlueGreen.BlueImage
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].ready != candidates[j].ready {
			return candidates[i].ready > candidates[j].ready
		}
		if candidates[i].total != candidates[j].total {
			return candidates[i].total > candidates[j].total
		}
		score := func(c *candidate) int {
			if expectedFromCurrentVersion != "" && c.image == expectedFromCurrentVersion {
				return 2
			}
			if blueHint != "" && c.image == blueHint {
				return 1
			}
			return 0
		}
		if score(candidates[i]) != score(candidates[j]) {
			return score(candidates[i]) > score(candidates[j])
		}
		return candidates[i].rev < candidates[j].rev
	})

	return candidates[0].rev, candidates[0].image, nil
}

func observedServingImage(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, revision string) (string, string, error) {
	set, err := servingVoterSet(ctx, reader, cluster, portworkload.RecordedVoterTopology(cluster))
	if err != nil || set == nil {
		return revision, "", err
	}
	image := portworkload.OpenBaoContainerImage(&set.Spec.Template.Spec)
	if reversedVoterImage(cluster, set) == "" {
		return revision, image, nil
	}
	pods, err := servingVoterPods(ctx, reader, cluster, set)
	if err != nil {
		return revision, "", err
	}
	return revision, inferredBlueImageReference(cluster, set, pods, image), nil
}

// A return to BlueGreen can leave a new digest in the template while
// the promoted voters run the previous image. Require all ordinals to
// confirm that reference. A partial or mixed pool proves neither image.
func inferredBlueImageReference(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, pods []corev1.Pod, published string) string {
	previous := reversedVoterImage(cluster, set)
	if previous == "" || previous == published {
		return published
	}
	if set.Spec.Replicas == nil || *set.Spec.Replicas < 1 {
		return ""
	}
	// OnDelete can leave CurrentRevision on the old template after
	// every Pod has been recreated from UpdateRevision.
	var retained, updated int32
	for i := range pods {
		pod := &pods[i]
		if !resourceownership.IsStatefulSetPod(pod, set) || pod.UID == "" || pod.DeletionTimestamp != nil {
			continue
		}
		if portworkload.MatchesPromotedVoter(set, pod) {
			retained++
		} else if set.Status.UpdateRevision != "" && pod.Labels[appsv1.StatefulSetRevisionLabel] == set.Status.UpdateRevision &&
			portworkload.OpenBaoContainerImage(&pod.Spec) == published {
			updated++
		}
	}
	switch *set.Spec.Replicas {
	case retained:
		return previous
	case updated:
		return published
	default:
		return ""
	}
}

func ownedStatefulSetRevision(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet) (string, string) {
	rev := set.Spec.Template.Labels[constants.LabelOpenBaoRevision]
	if rev == "" || set.Name != resourceidentity.VoterStatefulSetName(cluster, rev) ||
		set.Name == resourceidentity.ReadReplicaStatefulSetName(cluster) || set.DeletionTimestamp != nil ||
		!resourceownership.HasManagedControllerOwnerProof(set, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return "", ""
	}
	for _, container := range set.Spec.Template.Spec.Containers {
		if container.Name == constants.ContainerBao && strings.TrimSpace(container.Image) != "" {
			return rev, container.Image
		}
	}
	return "", ""
}
