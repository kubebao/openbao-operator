package workload

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	only, err := resourceownership.SoleVoterSet(ctx, reader, cluster)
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

// Use the recorded pool even when another pool has more Ready Pods.
// Only an installation with no serving identity needs a discovery list.
func resolveBluePublication(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (string, string, error) {
	bg := cluster.Status.BlueGreen
	if cluster.Status.ServingVoters() != nil || (bg != nil && (bg.BlueRevision != "" || bg.BlueControllerRevision != "")) {
		return observedServingImage(ctx, reader, cluster, portworkload.ServingVoterPool(&cluster.Status).Revision)
	}

	set, err := resourceownership.SoleVoterSet(ctx, reader, cluster)
	if err != nil || set == nil {
		return "", "", err
	}
	rev, image := ownedStatefulSetRevision(cluster, set)
	// A switch from RollingUpdate can leave Blue on the original name.
	// An empty revision identifies that publication only after adoption.
	original := bg != nil && bg.Phase == openbaov1alpha1.PhaseIdle && cluster.Status.Initialized
	if image == "" || (rev == "" && !original) {
		return "", "", fmt.Errorf("cannot adopt voter StatefulSet %s without a verified Blue revision", set.Name)
	}

	// A previous operator can leave stale labels on a Pod. Its controlling
	// StatefulSet and ordinal identify the publication.
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))); err != nil {
		return "", "", fmt.Errorf("list Pods for voter adoption: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp == nil && resourceownership.IsStatefulSetPod(pod, set) {
			return rev, inferredBlueImageReference(cluster, set, pods.Items, image), nil
		}
	}
	if !cluster.Status.Initialized && set.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return rev, image, nil
	}
	return "", "", fmt.Errorf("no owned Pods confirm voter StatefulSet %s", set.Name)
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
	image := strings.TrimSpace(portworkload.OpenBaoContainerImage(&set.Spec.Template.Spec))
	if image == "" || !resourceownership.IsVoterSet(cluster, set) {
		return "", ""
	}
	return set.Spec.Template.Labels[constants.LabelOpenBaoRevision], image
}
