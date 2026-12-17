package rolling

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const voterRetryHoldValue = "true"

type retryResetContext struct {
	Cluster     types.UID `json:"clusterUID"`
	StatefulSet types.UID `json:"statefulSetUID"`
	Revision    string    `json:"revision"`
	Image       string    `json:"image"`
	Attempt     string    `json:"attempt"`
	StartedAt   string    `json:"startedAt"`
	Request     string    `json:"request"`
}

type retryResetPod struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

type retryResetPlan struct {
	Version          int               `json:"version"`
	Context          retryResetContext `json:"context"`
	Pods             []retryResetPod   `json:"pods"`
	Complete         bool              `json:"complete,omitempty"`
	PriorReplacement bool              `json:"priorReplacement,omitempty"`
}

// resetRolloutPodsForRetry persists old Pod identities before resetting any Pod.
// A replacement UID observes the previous deletion, even if its response or the
// retry acknowledgement was lost. Each remaining deletion gets a fresh Raft gate.
func (m *Manager) resetRolloutPodsForRetry(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return nil
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	hold := sts.Annotations[constants.AnnotationVoterRetryHold]
	if hold != "" && hold != voterRetryHoldValue {
		return retryResetWaiting("invalid rolling retry hold")
	}
	held := hold == voterRetryHoldValue
	if err := resourceownership.RequireOwnerProof("prepare rolling retry resets", sts, cluster); err != nil {
		return err
	}
	if sts.DeletionTimestamp != nil {
		return retryResetWaiting("waiting for voter StatefulSet deletion")
	}
	previous, found, err := readRetryResetPlan(sts)
	if err != nil {
		return err
	}
	if found && previous.Context == retryResetIdentity(cluster, sts) && previous.Complete {
		if err := validateRetryResetPlan(sts, previous); err != nil {
			return err
		}
		if !retryTemplateCurrent(sts, cluster) {
			return retryResetWaiting("StatefulSet template has not observed the rendered retry target")
		}
		return nil // Retry acknowledgement was lost; do not repeat completed repairs.
	}
	if replicas > 1 {
		if err := m.holdVotersForRetry(ctx, cluster, sts); err != nil {
			return err
		}
		held = true
	}
	if !retryTemplateCurrent(sts, cluster) {
		return retryResetWaiting("StatefulSet template has not observed the rendered retry target")
	}
	plan, err := m.prepareRetryResetPlan(ctx, cluster, sts, held)
	if err != nil {
		return err
	}
	pod, err := m.nextRetryResetPod(ctx, sts, plan)
	if err != nil {
		return err
	}
	if pod != nil {
		if replicas > 1 {
			if err := m.guardRetryReset(ctx, logger, cluster, sts, plan, pod); err != nil {
				return err
			}
		}
		err := m.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
		if apierrors.IsConflict(err) {
			return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("retry voter changed before deletion: %w", err))
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		logger.Info("Reset voter Pod for rolling retry", "pod", pod.Name, "uid", pod.UID)
		if replicas > 1 {
			return retryResetWaiting("waiting for the reset voter to rejoin")
		}
	}
	if held {
		return m.finishVoterRetryRepairs(ctx, logger, cluster, sts, plan)
	}
	return nil
}

// Keep the checkpoint in descending order. An original Pod that is no longer
// Ready takes priority because it would block every other replacement.
func (m *Manager) nextRetryResetPod(ctx context.Context, sts *appsv1.StatefulSet, plan retryResetPlan) (*corev1.Pod, error) {
	var candidate *corev1.Pod
	for _, reset := range plan.Pods {
		pod := &corev1.Pod{}
		err := m.jobReader().Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: reset.Name}, pod)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pod.UID != reset.UID || retryPodMatchesTemplate(pod, sts) {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "StatefulSet" || owner.UID != sts.UID {
			return nil, retryResetWaiting("retry Pod does not match the StatefulSet owner")
		}
		if pod.DeletionTimestamp != nil {
			return nil, retryResetWaiting("waiting for a previously requested Pod deletion")
		}
		if !isPodReady(pod) {
			return pod, nil
		}
		if candidate == nil {
			candidate = pod
		}
	}
	return candidate, nil
}

func (m *Manager) guardRetryReset(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, plan retryResetPlan, pod *corev1.Pod,
) error {
	if m.voterRolloutGuard == nil {
		return retryResetWaiting("authenticated Raft voter rollout guard is unavailable")
	}
	if err := m.voterRolloutGuard.CheckVoterRetry(ctx, logger, cluster, sts, pod); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("hold rolling retry reset: %w", err))
	}
	// The mounted ConfigMap can change during the Raft reads without
	// changing the StatefulSet or the selected Pod.
	if err := m.voterRolloutGuard.CheckVoterUpgradeConfig(ctx, cluster, sts); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("hold rolling retry reset: %w", err))
	}
	// The Raft reads can outlive a retry request or its checkpoint. The Pod
	// preconditions cannot detect a change to either of those objects.
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return err
	}
	if current.DeletionTimestamp != nil || current.Spec.Paused || current.Generation != cluster.Generation ||
		!upgrade.UpgradeFailed(current.Status.Upgrade) || !upgrade.RetryRequestPending(current) ||
		retryResetIdentity(current, sts) != plan.Context {
		return rollingAttemptChanged()
	}
	live := &appsv1.StatefulSet{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return err
	}
	if live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion || live.DeletionTimestamp != nil {
		return rollingAttemptChanged()
	}
	return nil
}

func retryTemplateCurrent(sts *appsv1.StatefulSet, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	resolved := strings.TrimSpace(sts.Annotations[constants.AnnotationResolvedMainImage])
	return statefulSetTemplateCurrent(sts, cluster) && resolved != "" && strings.TrimSpace(baoContainerImage(sts.Spec.Template.Spec.Containers)) == resolved
}

func (m *Manager) holdVotersForRetry(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType && sts.Annotations[constants.AnnotationVoterRetryHold] == voterRetryHoldValue {
		return nil
	}
	updated := sts.DeepCopy()
	updated.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
	portworkload.RecordVoterRetryPartition(cluster, sts, updated)
	if err := m.client.Patch(ctx, updated, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return err
	}
	*sts = *updated.DeepCopy()
	return nil
}

func retryResetIdentity(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) retryResetContext {
	identity := retryResetContext{Cluster: cluster.UID, StatefulSet: sts.UID, Revision: sts.Status.UpdateRevision,
		Image: baoContainerImage(sts.Spec.Template.Spec.Containers), Attempt: cluster.Status.Upgrade.ExecutionID, Request: upgrade.RetryRequestValue(cluster)}
	if started := cluster.Status.Upgrade.StartedAt; started != nil {
		identity.StartedAt = started.UTC().Format(time.RFC3339Nano)
	}
	return identity
}

// A new template or retry request changes the reset plan, but cannot undo
// the first replacement in this upgrade attempt.
func (p retryResetPlan) sameAttempt(id retryResetContext) bool {
	return id.Cluster != "" && id.StatefulSet != "" && (id.Attempt != "" || id.StartedAt != "") &&
		p.Context.Cluster == id.Cluster && p.Context.StatefulSet == id.StatefulSet &&
		p.Context.Attempt == id.Attempt && p.Context.StartedAt == id.StartedAt
}

func (p retryResetPlan) originalUID(name string) types.UID {
	for _, original := range p.Pods {
		if original.Name == name {
			return original.UID
		}
	}
	return ""
}

func retryVoterIdentified(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	return pod.UID != "" && pod.DeletionTimestamp == nil && pod.Labels[appsv1.StatefulSetRevisionLabel] != "" &&
		resourceownership.IsStatefulSetPod(pod, sts)
}

// Workload can correct the template between deletion and recreation. A
// selected voter can rejoin on an intermediate revision. Check the original
// UID only after confirming the live Pod's identity and ownership.
func (p retryResetPlan) observesReplacement(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	original := p.originalUID(pod.Name)
	if original == "" || original == pod.UID || p.Context.Revision == "" {
		return false
	}
	revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
	return revision == p.Context.Revision || revision == sts.Status.UpdateRevision ||
		(sts.Status.CurrentRevision != "" && revision != sts.Status.CurrentRevision)
}

func readRetryResetPlan(sts *appsv1.StatefulSet) (retryResetPlan, bool, error) {
	var plan retryResetPlan
	data := sts.Annotations[constants.AnnotationVoterRetryReset]
	if data == "" {
		return plan, false, nil
	}
	if err := json.Unmarshal([]byte(data), &plan); err != nil || plan.Version != 1 {
		return plan, true, retryResetWaiting("invalid rolling retry reset checkpoint")
	}
	return plan, true, nil
}

func retryResetWaiting(reason string) error {
	return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("%s", reason))
}

// Keep each selected Pod's original UID until we can check its replacement.
// The next plan can omit voters that already run the corrected template.
func (m *Manager) readRetryResetVoter(ctx context.Context, sts *appsv1.StatefulSet, name string, planned bool) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	err := m.jobReader().Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod)
	if apierrors.IsNotFound(err) {
		if planned {
			return nil, retryResetWaiting("waiting for voter recreation before replanning")
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if planned && !retryVoterIdentified(sts, pod) {
		return nil, retryResetWaiting("waiting for voter identity before replanning")
	}
	return pod, nil
}

func (m *Manager) prepareRetryResetPlan(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, held bool) (retryResetPlan, error) {
	identity := retryResetIdentity(cluster, sts)
	previous, found, err := readRetryResetPlan(sts)
	if err != nil {
		return previous, err
	}
	if found && previous.Context == identity {
		return previous, validateRetryResetPlan(sts, previous)
	}
	sameAttempt := found && held && portworkload.SameServerVersion(cluster) && previous.sameAttempt(identity)
	if sameAttempt {
		if err := validateRetryResetPlan(sts, previous); err != nil {
			return previous, err
		}
	}
	plan := retryResetPlan{Version: 1, Context: identity, PriorReplacement: sameAttempt && previous.PriorReplacement}
	ordinals := retryResetOrdinals(cluster)
	if held {
		ordinals = nil
		if sts.Spec.Replicas != nil {
			for n := int32(0); n < *sts.Spec.Replicas; n++ {
				ordinals = append(ordinals, n)
			}
		}
	}
	sort.Slice(ordinals, func(i, j int) bool { return ordinals[i] > ordinals[j] })
	partition := int32(0)
	if update := sts.Spec.UpdateStrategy.RollingUpdate; update != nil && update.Partition != nil {
		partition = *update.Partition
	}
	for _, ordinal := range ordinals {
		if !held && ordinal < partition {
			continue
		} // Not released: normal advancement owns this replacement.
		name := portworkload.StableVoterPodName(cluster, ordinal)
		planned := sameAttempt && previous.originalUID(name) != ""
		pod, err := m.readRetryResetVoter(ctx, sts, name, planned)
		if err != nil {
			return plan, err
		}
		if pod == nil {
			continue
		}
		if planned {
			plan.PriorReplacement = plan.PriorReplacement || previous.observesReplacement(sts, pod)
		}
		if retryPodMatchesTemplate(pod, sts) {
			continue
		}
		plan.Pods = append(plan.Pods, retryResetPod{Name: name, UID: pod.UID})
	}
	if err := validateRetryResetPlan(sts, plan); err != nil {
		return plan, err
	}
	if len(plan.Pods) == 0 && !held {
		return plan, nil
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return plan, err
	}
	updated := sts.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[constants.AnnotationVoterRetryReset] = string(data)
	if err := m.client.Patch(ctx, updated, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return plan, err
	}
	*sts = *updated
	return plan, nil
}

func retryPodMatchesTemplate(pod *corev1.Pod, sts *appsv1.StatefulSet) bool {
	return isPodReady(pod) && pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision &&
		baoContainerImage(pod.Spec.Containers) == baoContainerImage(sts.Spec.Template.Spec.Containers)
}

func validateRetryResetPlan(sts *appsv1.StatefulSet, plan retryResetPlan) error {
	allowed := map[string]bool{}
	if sts.Spec.Replicas != nil {
		for n := int32(0); n < *sts.Spec.Replicas; n++ {
			allowed[fmt.Sprintf("%s-%d", sts.Name, n)] = true
		}
	}
	seen := map[string]bool{}
	seenUIDs := map[types.UID]bool{}
	for _, pod := range plan.Pods {
		if !allowed[pod.Name] || pod.UID == "" || seen[pod.Name] || seenUIDs[pod.UID] {
			return retryResetWaiting("retry reset checkpoint has invalid voter identities")
		}
		seen[pod.Name] = true
		seenUIDs[pod.UID] = true
	}
	return nil
}

// Convert only after every voter has the requested revision and fresh Raft health.
// RollingUpdate at partition zero then changes no Pod and lets Kubernetes converge
// its revision counters before the existing managed finalization checks run.
func (m *Manager) finishVoterRetryRepairs(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, plan retryResetPlan) error {
	if err := m.checkRaftVoterRolloutForStatefulSet(ctx, logger, cluster, sts, "", false); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("wait for repaired voter templates: %w", err))
	}
	// Bind completion to the same checkpoint that selected the last reset.
	updated := sts.DeepCopy()
	partition := int32(0)
	updated.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	delete(updated.Annotations, constants.AnnotationVoterRetryHold)
	delete(updated.Annotations, constants.AnnotationVoterRetryPartition)
	plan.Complete = true
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	updated.Annotations[constants.AnnotationVoterRetryReset] = string(data)
	err = m.client.Patch(ctx, updated, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{}), client.FieldOwner(constants.FieldOwnerVoterRollout))
	if apierrors.IsConflict(err) {
		return rollingAttemptChanged()
	}
	return err
}
