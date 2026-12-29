package workload

import (
	"context"
	"errors"
	"fmt"
	"strings"

	imagename "github.com/google/go-containerregistry/pkg/name"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portsecurity "github.com/kubebao/openbao-operator/internal/port/security"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ServingVoters describes one Kubernetes observation. The published count can
// differ from both the request and an upgrade target. Only a complete inventory
// supplies Pods. A nil ready count means readiness could not be verified.
type ServingVoters struct {
	StatefulSet       *appsv1.StatefulSet
	PublishedReplicas int32
	Pods              []corev1.Pod
	ReadyReplicas     *int32
}

// Available reports Pod readiness. It grants no permission to disrupt a voter.
func (v ServingVoters) Available() bool {
	return v.PublishedReplicas > 0 && v.ReadyReplicas != nil && *v.ReadyReplicas == v.PublishedReplicas
}

// AwaitingRollingPublication reports that the serving set still carries an
// earlier request. It cannot predict whether publication will replace a Pod.
func (v ServingVoters) AwaitingRollingPublication(cluster *api.OpenBaoCluster) bool {
	if v.StatefulSet == nil || portworkload.EffectiveStrategy(cluster) != api.UpdateStrategyRollingUpdate {
		return false
	}
	source, ok := readVoterTemplate(v.StatefulSet).sourceGeneration(cluster)
	return ok && source < cluster.Generation
}

// PublishedForRequest checks whether the serving template can describe
// adoption of this request. Blue can be healthy while Green is still joining.
func (v ServingVoters) PublishedForRequest(cluster *api.OpenBaoCluster) bool {
	if v.StatefulSet == nil || len(v.Pods) == 0 || cluster.Generation < 1 || v.PublishedReplicas != cluster.Spec.Replicas {
		return false
	}
	template := readVoterTemplate(v.StatefulSet)
	if !template.currentGeneration(cluster) || template.version != cluster.Spec.Version {
		return false
	}
	if portworkload.PublishedRestartAt(v.StatefulSet) != portworkload.RequestedRestartAt(cluster) || !template.matchesRequestedImage(cluster) {
		return false
	}
	if bg := cluster.Status.BlueGreen; bg != nil && bg.GreenRevision != "" {
		return v.StatefulSet.Spec.Template.Labels[constants.LabelOpenBaoRevision] == strings.TrimSpace(bg.GreenRevision)
	}
	return true
}

// A verified digest can serve several tags. The publisher records the
// source it resolved, even when it uses a previously accepted request.
func (v voterTemplate) matchesRequestedImage(cluster *api.OpenBaoCluster) bool {
	requested := resourceidentity.OpenBaoSpecImage(cluster)
	if v.sts.Annotations[constants.AnnotationVoterTemplateSource] != requested || v.image == "" ||
		v.image != portworkload.OpenBaoContainerImage(&v.sts.Spec.Template.Spec) {
		return false
	}
	if requested == v.image {
		return true
	}
	if !portsecurity.IsMainImageVerificationEnabled(cluster) {
		return false
	}
	tag, err := imagename.NewTag(requested)
	if err != nil {
		return false
	}
	digest, err := imagename.NewDigest(v.image)
	return err == nil && tag.Context().Name() == digest.Context().Name()
}

// RetainsPriorRevision reports a deliberate hold after promotion. An idle
// BlueGreen set uses OnDelete. A switch back to rolling can preserve that
// same hold with a partition until another rollout takes ownership.
func (v ServingVoters) RetainsPriorRevision(cluster *api.OpenBaoCluster) bool {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.Phase != api.PhaseIdle || cluster.Status.Upgrade != nil || v.StatefulSet == nil {
		return false
	}
	template := readVoterTemplate(v.StatefulSet)
	return portworkload.SettledVoterPromotion(cluster, v.StatefulSet) ||
		(portworkload.DesiredStrategy(cluster) == api.UpdateStrategyBlueGreen && template.blueGreenOnDelete(cluster) && !template.hasReplacementHold())
}

// UpdatedReplicas counts Pods on the serving template, even if they are
// unready or the user has since requested another template.
func (v ServingVoters) UpdatedReplicas() *int32 {
	sts := v.StatefulSet
	if sts == nil || len(v.Pods) == 0 || sts.Status.UpdateRevision == "" ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) == "" {
		return nil
	}
	var updated int32
	for i := range v.Pods {
		p := &v.Pods[i]
		if p.Labels[appsv1.StatefulSetRevisionLabel] == "" || portworkload.OpenBaoContainerImage(&p.Spec) == "" {
			return nil
		}
		if portworkload.AtPublishedRevision(sts, p) {
			updated++
		}
	}
	return &updated
}

// ObserveServingVoters reads the serving publication on either side of one
// Pod list. The cluster resource version alone cannot detect a concurrent
// scale, template edit or replacement of the StatefulSet.
func ObserveServingVoters(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (ServingVoters, error) {
	topology := portworkload.RecordedVoterTopology(cluster)
	sts, err := servingVoterSet(ctx, reader, cluster, topology)
	if err != nil || sts == nil {
		return ServingVoters{}, err
	}
	v := ServingVoters{StatefulSet: sts}
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return v, nil
	}
	v.PublishedReplicas = replicas
	if sts.Generation < 1 || sts.Status.ObservedGeneration != sts.Generation || sts.Status.Replicas != replicas {
		return v, nil
	}
	pods, err := servingVoterPods(ctx, reader, cluster, sts)
	if err != nil || len(pods) == 0 {
		return v, err
	}
	live, err := servingVoterSet(ctx, reader, cluster, topology)
	if err != nil {
		return ServingVoters{}, err
	}
	if live == nil || live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion {
		return v, nil
	}
	v.Pods = pods
	v.ReadyReplicas = observedReadyReplicas(sts.Status.ReadyReplicas, v.Pods)
	return v, nil
}

func servingVoterPods(
	ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
) ([]corev1.Pod, error) {
	revision := sts.Spec.Template.Labels[constants.LabelOpenBaoRevision]
	selector := labels.SelectorFromSet(resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, revision))
	if revision == "" {
		// During a strategy change the original Blue set has no revision
		// label. An unqualified list would also include the Green Pods.
		original, err := labels.NewRequirement(constants.LabelOpenBaoRevision, selection.DoesNotExist, nil)
		if err != nil {
			return nil, err
		}
		selector = selector.Add(*original)
	}
	var pods corev1.PodList
	filter := client.MatchingLabelsSelector{Selector: selector}
	if err := reader.List(ctx, &pods, client.InNamespace(cluster.Namespace), filter); err != nil {
		return nil, fmt.Errorf("list Pods for voter StatefulSet %s: %w", sts.Name, err)
	}
	if pods.Continue != "" || ptr.Deref(pods.RemainingItemCount, 0) != 0 ||
		!completeVoterPool(sts, selector, pods.Items) {
		return nil, nil
	}
	return pods.Items, nil
}

func servingVoterSet(
	ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, topology portworkload.VoterTopology,
) (*appsv1.StatefulSet, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil && cluster.Status.AcceptedUpgradeStrategy != api.UpdateStrategyRollingUpdate && cluster.Status.CurrentVersion == "" {
		return bootstrapVoterSet(ctx, reader, cluster)
	}
	if bg == nil && topology.BlueGreen {
		return nil, nil
	}
	if bg != nil {
		green := strings.TrimSpace(bg.GreenRevision)
		if (green != "" && green == topology.BlueRevision) || (bg.Phase == api.PhaseCleanup && green == "") {
			return nil, nil
		}
	}
	name := resourceidentity.VoterStatefulSetName(cluster, topology.ActiveRevision)
	if name == resourceidentity.ReadReplicaStatefulSetName(cluster) {
		return nil, nil
	}
	var sts appsv1.StatefulSet
	if err := reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &sts); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if sts.Name != name {
		return nil, nil
	}
	return ownedServingSet(cluster, &sts), nil
}

// Until the first strategy and revision are recorded, use the unique managed
// publication. Neither the requested image nor the more ready pool identifies Blue.
func bootstrapVoterSet(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	set, err := initialVoterSet(ctx, reader, cluster)
	if errors.Is(err, errMultipleVoterSets) || errors.Is(err, errIncompleteVoterSets) {
		return nil, nil
	}
	if err != nil || set == nil {
		return nil, err
	}
	if set.Name == cluster.Name && cluster.Status.AcceptedUpgradeStrategy == api.UpdateStrategyBlueGreen {
		return nil, nil
	}
	if set.Name != cluster.Name && initialBlueStatus(cluster, set) == nil {
		return nil, nil
	}
	return ownedServingSet(cluster, set), nil
}

func ownedServingSet(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) *appsv1.StatefulSet {
	revision := sts.Spec.Template.Labels[constants.LabelOpenBaoRevision]
	if sts.Name != resourceidentity.VoterStatefulSetName(cluster, revision) {
		return nil
	}
	if sts.UID == "" || sts.ResourceVersion == "" || sts.DeletionTimestamp != nil ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil
	}
	pool := sts.Spec.Template.Labels[constants.LabelOpenBaoWorkloadPool]
	if pool != "" && pool != constants.LabelValueOpenBaoWorkloadPoolVoter {
		return nil
	}
	return sts
}

func completeVoterPool(
	sts *appsv1.StatefulSet, selector labels.Selector, pods []corev1.Pod,
) bool {
	if len(pods) != int(*sts.Spec.Replicas) {
		return false
	}
	names := make(map[string]bool, len(pods))
	uids := make(map[types.UID]bool, len(pods))
	for i := range pods {
		p := &pods[i]
		if p.UID == "" || uids[p.UID] || names[p.Name] ||
			p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
			return false
		}
		if !selector.Matches(labels.Set(p.Labels)) || !resourceownership.IsStatefulSetPod(p, sts) {
			return false
		}
		names[p.Name], uids[p.UID] = true, true
	}
	return true
}

func observedReadyReplicas(reported int32, pods []corev1.Pod) *int32 {
	var ready int32
	for i := range pods {
		r := voterReadiness(&pods[i])
		if r == corev1.ConditionTrue {
			ready++
		} else if r != corev1.ConditionFalse {
			return nil
		}
	}
	if ready != reported {
		return nil
	}
	return &ready
}

// Missing or stale readiness cannot establish a count of zero. Older
// Kubernetes versions omit observedGeneration on Pods and their conditions.
func voterReadiness(pod *corev1.Pod) corev1.ConditionStatus {
	if observed := pod.Status.ObservedGeneration; observed != 0 && observed != pod.Generation {
		return corev1.ConditionUnknown
	}
	var ready *corev1.PodCondition
	for i := range pod.Status.Conditions {
		condition := &pod.Status.Conditions[i]
		if condition.Type != corev1.PodReady {
			continue
		}
		if ready != nil || condition.ObservedGeneration != 0 && condition.ObservedGeneration != pod.Generation {
			return corev1.ConditionUnknown
		}
		ready = condition
	}
	if ready == nil {
		return corev1.ConditionUnknown
	}
	if ready.Status == corev1.ConditionTrue && pod.Status.Phase != "" && pod.Status.Phase != corev1.PodRunning {
		return corev1.ConditionUnknown
	}
	return ready.Status
}
