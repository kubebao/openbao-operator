package rolling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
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

// A legacy attempt lacks a recorded population. Bind its retry to the
// voters we actually repair, even if a reduction is already requested.
func (m *Manager) prepareRetryVoters(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (int32, error) {
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return 0, err
	}
	return replicas, m.repairVoters(ctx, logger, cluster, sts, replicas)
}

// repairVoters persists old Pod identities before resetting any Pod.
// A replacement UID observes the previous deletion, even if its response or the
// retry acknowledgement was lost. Each remaining deletion gets a fresh Raft gate.
func (m *Manager) repairVoters(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) error {
	if err := resourceownership.RequireOwnerProof("prepare rolling retry resets", sts, cluster); err != nil {
		return err
	}
	if sts.DeletionTimestamp != nil {
		return retryResetWaiting("waiting for voter StatefulSet deletion")
	}
	plan, err := m.prepareRetryResetPlan(ctx, cluster, sts)
	if err != nil || plan.Complete {
		return err
	}
	activation := portworkload.VoterActivation{RetryUID: plan.originalUID}
	step, err := m.observeVoterActivation(ctx, sts, activation)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return operatorerrors.WrapTransientKubernetesAPI(err)
	}
	if err != nil {
		return err
	}
	if step.Action == portworkload.WaitForVoter {
		return retryResetWaiting("waiting for a previously requested Pod deletion or voter publication")
	}
	if step.Action == portworkload.RepairVoter {
		if err := m.resetOriginalVoter(ctx, logger, cluster, sts, plan, step.Pod); err != nil {
			return err
		}
		if replicas > 1 {
			return retryResetWaiting("waiting for the reset voter to rejoin")
		}
	}
	if sts.Annotations[constants.AnnotationVoterRetryHold] == voterRetryHoldValue {
		return m.finishVoterRetryRepairs(ctx, logger, cluster, sts, plan)
	}
	return nil
}

func (m *Manager) resetOriginalVoter(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, plan retryResetPlan, pod *corev1.Pod,
) error {
	if err := m.guardRetryReset(ctx, logger, cluster, sts, plan, pod); err != nil {
		return err
	}
	err := resourceapply.DeleteVoter(ctx, m.jobReader(), m.client, sts, pod)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("retry voter changed before deletion: %w", err))
	}
	if err != nil {
		return err
	}
	logger.Info("Reset voter Pod for rolling retry", "pod", pod.Name, "uid", pod.UID)
	return nil
}

func (m *Manager) guardRetryReset(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, plan retryResetPlan, pod *corev1.Pod,
) error {
	// Reader health checks can outlive a Raft observation or the
	// mounted configuration. Check both again after the network calls.
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) > 0 {
		ready, err := m.readersOnPublication(ctx, logger, cluster, sts)
		if err != nil {
			return err
		}
		if !ready {
			return retryResetWaiting("waiting for readers on the retry image")
		}
	}
	if *sts.Spec.Replicas > 1 {
		if m.voterRolloutGuard == nil {
			return retryResetWaiting("authenticated Raft voter rollout guard is unavailable")
		}
		if err := m.voterRolloutGuard.CheckVoterRetry(ctx, logger, cluster, sts, pod); err != nil {
			return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("hold rolling retry reset: %w", err))
		}
	}
	return m.checkRetryAuthority(ctx, cluster, sts, plan)
}

// A Raft observation can outlive the retry request or the mounted
// configuration. Recheck both before deletion and before releasing the hold.
func (m *Manager) checkRetryAuthority(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, plan retryResetPlan,
) error {
	if err := m.checkVoterConfig(ctx, cluster, sts); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("hold rolling retry reset: %w", err))
	}
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
		return err
	}
	if !portworkload.CurrentRollingRequest(cluster, current) ||
		!upgrade.UpgradeFailed(current.Status.Upgrade) || upgrade.PendingRequests(current).Retry == "" ||
		retryResetIdentity(current, sts) != plan.Context {
		return rollingAttemptChanged()
	}
	return nil
}

func retryTemplateCurrent(sts *appsv1.StatefulSet, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	resolved := strings.TrimSpace(sts.Annotations[constants.AnnotationResolvedMainImage])
	return statefulSetTemplateCurrent(sts, cluster) && sts.Status.UpdateRevision != "" &&
		resolved != "" && strings.TrimSpace(portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec)) == resolved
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
	if err := resourceapply.PatchVoterRollout(ctx, m.client, sts, updated); err != nil {
		return err
	}
	*sts = *updated.DeepCopy()
	return nil
}

func retryResetIdentity(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) retryResetContext {
	identity := retryResetContext{Cluster: cluster.UID, StatefulSet: sts.UID, Revision: sts.Status.UpdateRevision,
		Image: portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec), Attempt: cluster.Status.Upgrade.ExecutionID, Request: upgrade.Requests(cluster).Retry}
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

// After verifying the live voter and the upgrade attempt, compare Pod UIDs.
// A replacement can run the original revision if Workload restored the
// template while Kubernetes was recreating the Pod.
func (p retryResetPlan) observesReplacement(pod *corev1.Pod) bool {
	original := p.originalUID(pod.Name)
	return p.Context.Revision != "" && original != "" && original != pod.UID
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
	if !retryVoterIdentified(sts, pod) {
		return nil, retryResetWaiting("waiting for voter identity before recording retry targets")
	}
	return pod, nil
}

func (m *Manager) prepareRetryResetPlan(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (retryResetPlan, error) {
	hold := sts.Annotations[constants.AnnotationVoterRetryHold]
	if hold != "" && hold != voterRetryHoldValue {
		return retryResetPlan{}, retryResetWaiting("invalid rolling retry hold")
	}
	previous, found, err := readRetryResetPlan(sts)
	if err != nil {
		return previous, err
	}
	identity := retryResetIdentity(cluster, sts)
	resuming := found && previous.Context == identity
	// A completed checkpoint can outlive a lost acknowledgement. Do not
	// enter OnDelete again or rebuild the list of original Pod UIDs.
	if *sts.Spec.Replicas > 1 && (!resuming || !previous.Complete) {
		if err := m.holdVotersForRetry(ctx, cluster, sts); err != nil {
			return previous, err
		}
	}
	if !retryTemplateCurrent(sts, cluster) {
		return previous, retryResetWaiting("StatefulSet template has not observed the rendered retry target")
	}
	if resuming {
		return previous, validateRetryResetPlan(sts, previous)
	}
	held := sts.Annotations[constants.AnnotationVoterRetryHold] == voterRetryHoldValue
	if !held && cluster.Status.Upgrade.CurrentPartition == 0 {
		// A completed single-voter checkpoint has no pending reset.
		return retryResetPlan{}, nil
	}
	if !held || !previous.sameAttempt(identity) {
		previous = retryResetPlan{}
	}
	return m.recordRetryOriginals(ctx, sts, identity, previous, held)
}

func (m *Manager) recordRetryOriginals(ctx context.Context, sts *appsv1.StatefulSet, identity retryResetContext,
	previous retryResetPlan, held bool,
) (retryResetPlan, error) {
	if err := validateRetryResetPlan(sts, previous); err != nil {
		return previous, err
	}
	plan := retryResetPlan{Version: 1, Context: identity, PriorReplacement: previous.PriorReplacement}
	// A single voter can still have an unreleased partition. Only normal
	// advancement may release it. OnDelete holds cover all published voters.
	first := portworkload.VoterPartition(sts)
	if first < 0 {
		return plan, retryResetWaiting("invalid voter partition before retry")
	}
	for ordinal := *sts.Spec.Replicas - 1; ordinal >= first; ordinal-- {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		planned := previous.originalUID(name) != ""
		pod, err := m.readRetryResetVoter(ctx, sts, name, planned)
		if err != nil {
			return plan, err
		}
		if pod == nil {
			continue
		}
		if planned {
			plan.PriorReplacement = plan.PriorReplacement || previous.observesReplacement(pod)
		}
		if portworkload.ReadyOnPublication(sts, pod) {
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
	updated := sts.DeepCopy()
	if err := m.patchRetryResetPlan(ctx, sts, updated, plan); err != nil {
		return plan, err
	}
	*sts = *updated
	return plan, nil
}

func (m *Manager) patchRetryResetPlan(ctx context.Context, sts, updated *appsv1.StatefulSet, plan retryResetPlan) error {
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[constants.AnnotationVoterRetryReset] = string(data)
	return resourceapply.PatchVoterRollout(ctx, m.client, sts, updated)
}

func validateRetryResetPlan(sts *appsv1.StatefulSet, plan retryResetPlan) error {
	if sts.Spec.Replicas == nil {
		return retryResetWaiting("retry reset requires the observed voter count")
	}
	seen := map[string]bool{}
	seenUIDs := map[types.UID]bool{}
	for _, pod := range plan.Pods {
		ordinal, ok := resourceidentity.StatefulSetPodOrdinal(sts.Name, pod.Name)
		if !ok || ordinal >= int64(*sts.Spec.Replicas) || pod.UID == "" || seen[pod.Name] || seenUIDs[pod.UID] {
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
	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, nil, false); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("wait for repaired voter templates: %w", err))
	}
	if err := m.checkRetryAuthority(ctx, cluster, sts, plan); err != nil {
		return err
	}
	// Bind completion to the same checkpoint that selected the last reset.
	updated := portworkload.WithPartition(sts, 0)
	delete(updated.Annotations, constants.AnnotationVoterRetryHold)
	delete(updated.Annotations, constants.AnnotationVoterRetryPartition)
	plan.Complete = true
	err := m.patchRetryResetPlan(ctx, sts, updated, plan)
	if apierrors.IsConflict(err) {
		return rollingAttemptChanged()
	}
	return err
}
