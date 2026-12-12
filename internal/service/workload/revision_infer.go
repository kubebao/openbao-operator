package workload

import (
	"context"
	"fmt"
	"sort"
	"strconv"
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
)

// InferActiveRevisionFromPods attempts to infer the currently running revision for a cluster
// from Pods controlled by verified StatefulSets. It looks up the revision and image
// in the owning StatefulSet template rather than trusting values from Pods.
func InferActiveRevisionFromPods(ctx context.Context, c client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (string, string, error) {
	if c == nil {
		return "", "", fmt.Errorf("client is required")
	}
	if cluster == nil {
		return "", "", fmt.Errorf("cluster is required")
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
		if entry == nil || !isRevisionPod(pod, entry.set) {
			continue
		}
		entry.total++
		if pod.Status.Phase == corev1.PodRunning && isPodReady(pod) {
			entry.ready++
		}
	}

	candidates := make([]*candidate, 0, len(bySet))
	for _, entry := range bySet {
		if entry.total > 0 {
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

func ownedStatefulSetRevision(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet) (string, string) {
	rev := set.Spec.Template.Labels[constants.LabelOpenBaoRevision]
	if rev == "" || set.Name != statefulSetNameWithRevision(cluster, rev) ||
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

func isRevisionPod(pod *corev1.Pod, set *appsv1.StatefulSet) bool {
	if !resourceownership.HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
		return false
	}
	ordinal, ok := statefulSetPodOrdinal(set.Name, pod.Name)
	if !ok {
		return false
	}
	start := int64(0)
	if set.Spec.Ordinals != nil {
		start = int64(set.Spec.Ordinals.Start)
	}
	return ordinal >= start && ordinal-start < int64(ptr.Deref(set.Spec.Replicas, 1))
}

// statefulSetPodOrdinal accepts only the canonical decimal suffix. The caller
// checks the ordinal against the range it manages.
func statefulSetPodOrdinal(setName, podName string) (int64, bool) {
	suffix, ok := strings.CutPrefix(podName, setName+"-")
	if !ok {
		return 0, false
	}
	ordinal, err := strconv.ParseUint(suffix, 10, 32)
	if err != nil || strconv.FormatUint(ordinal, 10) != suffix {
		return 0, false
	}
	return int64(ordinal), true
}

func isPodReady(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
