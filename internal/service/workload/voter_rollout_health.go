package workload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const voterObservationLifetime = time.Minute

type voterRolloutObservation struct {
	Context     string                              `json:"context"`
	Followers   map[string]voterFollowerObservation `json:"followers"`
	LeaderIndex uint64                              `json:"leaderIndex"`
	ObservedAt  time.Time                           `json:"observedAt"`
}

type voterFollowerObservation struct {
	Index       uint64 `json:"index"`
	LastContact string `json:"lastContact"`
}

type voterPodObservation struct {
	Name       string      `json:"name"`
	UID        string      `json:"uid"`
	ReadySince metav1.Time `json:"readySince"`
}

type voterDisruption struct {
	pods           []corev1.Pod
	target         string
	targetUID      string
	replacing      bool
	expectedLeader *bool
	mixed          bool
}

// CheckVoterRollout confirms the observed upgrade target after leadership
// transfer. Workload-only replacements have no authority to step it down.
func (m *Manager) CheckVoterRollout(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, pod *corev1.Pod, replacing bool) error {
	if in := portworkload.Transition(cluster); in != nil && in.VoterCorrection && pod == nil && !replacing {
		return m.checkVoterCorrection(ctx, logger, cluster, sts)
	}
	action := voterDisruption{replacing: replacing}
	if pod != nil {
		action.target, action.targetUID = pod.Name, string(pod.UID)
	}
	if replacing {
		if pod == nil || pod.UID == "" {
			return fmt.Errorf("%w: replacement requires a voter identity", portworkload.ErrVoterRolloutWaiting)
		}
		leader := false
		action.expectedLeader = &leader
	}
	return m.checkVoterDisruption(ctx, logger, cluster, sts, action)
}

// An accepted retry can correct a failed publication while one replacement
// is unavailable. Check every other member, including those still on the
// source revision. Publication alone does not authorize a deletion.
func (m *Manager) checkVoterCorrection(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if !observedVoterRevision(sts) {
		return portworkload.ErrVoterRolloutWaiting
	}
	action := voterDisruption{mixed: true}
	for ordinal := range *sts.Spec.Replicas {
		pod, err := resourceapply.ReadVoter(ctx, m.reader, sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil || pod.DeletionTimestamp != nil || pod.Labels[appsv1.StatefulSetRevisionLabel] == "" {
			return portworkload.ErrVoterRolloutWaiting
		}
		if portworkload.PodReady(pod) {
			continue
		}
		if action.replacing {
			return portworkload.ErrVoterRolloutWaiting
		}
		leader := false
		action.target, action.targetUID, action.replacing, action.expectedLeader = pod.Name, string(pod.UID), true, &leader
	}
	return m.checkVoterDisruption(ctx, logger, cluster, sts, action)
}

// CheckVoterRestart also verifies the choice between step-down and deletion
// against the same Raft configuration used to check the remaining voters.
func (m *Manager) CheckVoterRestart(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, target string, isLeader bool) error {
	return m.checkVoterDisruption(ctx, logger, cluster, sts, voterDisruption{target: target, replacing: true, expectedLeader: &isLeader})
}

// The first healthy observation is persisted. A later, changed Autopilot sample
// must show that every remaining voter reached that observation's leader index.
// This prevents cached pre-restart health from immediately releasing another Pod.
func (m *Manager) checkVoterDisruption(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, action voterDisruption,
) error {
	c, reader := m.client, m.reader
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return err
	}
	if replicas == 1 {
		return nil // A single voter already requires an outage for replacement.
	}
	if reader == nil {
		reader = c
	}
	if err := resourceownership.RequireOwnerProof("observe voter rollout", sts, cluster); err != nil {
		return err
	}
	pods, err := observeVoterPods(ctx, reader, sts, action)
	if err != nil {
		return resetVoterObservation(ctx, c, sts, err)
	}
	settings := portopenbao.ManagedAutopilot(&cluster.Spec, replicas)
	health, configIndex, err := m.observeVoterRaft(ctx, logger, cluster, pods, action, settings)
	if err != nil {
		return resetVoterObservation(ctx, c, sts, err)
	}
	contextKey := rolloutDigest(struct {
		StatefulSet, Revision, Template, Target, Leader string
		Replacing                                       bool
		Term, Configuration                             uint64
		Pods                                            []voterPodObservation
	}{string(sts.UID), sts.Status.UpdateRevision, sts.Annotations[constants.AnnotationVoterRolloutTemplate], action.target, health.LeaderID,
		action.replacing, health.LeaderTerm, configIndex, pods})
	// Membership calls can take time. Re-read identities before recording or
	// accepting the observation, and bind every write to the live StatefulSet RV.
	live := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return err
	}
	if live.UID != sts.UID || live.Generation != sts.Generation || live.Status.UpdateRevision != sts.Status.UpdateRevision {
		return fmt.Errorf("%w: StatefulSet changed during Raft observation", portworkload.ErrVoterRolloutWaiting)
	}
	confirmedPods, err := observeVoterPods(ctx, reader, live, action)
	if err != nil || rolloutDigest(confirmedPods) != rolloutDigest(pods) {
		return resetVoterObservation(ctx, c, live, fmt.Errorf("voter Pod identities or readiness changed during Raft observation"))
	}
	return checkVoterProgress(ctx, c, live, contextKey, health)
}

// Use the same live membership for the disruption check, leader check and
// configuration index bound to the next observation.
func (m *Manager) observeVoterRaft(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	pods []voterPodObservation, action voterDisruption, settings portopenbao.AutopilotConfig,
) (portopenbao.VoterRolloutHealth, uint64, error) {
	var health portopenbao.VoterRolloutHealth
	membership := m.raftMembership
	if membership == nil {
		return health, 0, fmt.Errorf("authenticated Raft membership observer is unavailable")
	}
	configuration, err := membership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return health, 0, err
	}
	state, err := membership.ReadRaftAutopilotState(ctx, logger, cluster)
	if err != nil {
		return health, 0, err
	}
	names := make([]string, len(pods))
	for i := range pods {
		names[i] = pods[i].Name
	}
	excluded := ""
	if action.replacing {
		excluded = action.target
	}
	health, err = portopenbao.CheckVoterDisruption(configuration, state, names, excluded, settings)
	if err != nil {
		return health, 0, err
	}
	if action.expectedLeader != nil && portopenbao.IsVoterLeader(configuration, action.target) != *action.expectedLeader {
		return health, 0, fmt.Errorf("leadership of %s differs between Raft and the Pod probe", action.target)
	}
	return health, configuration.Config.Index, nil
}

func checkVoterProgress(ctx context.Context, c client.Client, live *appsv1.StatefulSet, contextKey string, health portopenbao.VoterRolloutHealth) error {
	now := time.Now().UTC()
	current := voterRolloutObservation{Context: contextKey, Followers: make(map[string]voterFollowerObservation, len(health.Followers)), LeaderIndex: health.LeaderIndex, ObservedAt: now}
	for pod, peer := range health.Followers {
		current.Followers[pod] = voterFollowerObservation{Index: peer.LastIndex, LastContact: peer.LastContact}
	}
	var previous voterRolloutObservation
	decodeErr := json.Unmarshal([]byte(live.Annotations[constants.AnnotationVoterRolloutObservation]), &previous)
	if decodeErr != nil || previous.Context != current.Context || previous.ObservedAt.After(now) || now.Sub(previous.ObservedAt) > voterObservationLifetime {
		if err := writeVoterObservation(ctx, c, live, current); err != nil {
			return err
		}
		return fmt.Errorf("%w: awaiting a fresh Autopilot observation for the current Pods", portworkload.ErrVoterRolloutWaiting)
	}
	contactBoundsChanged, waiting := updateVoterContactBounds(&previous, current.Followers)
	if waiting != nil {
		if contactBoundsChanged {
			// Keep the original lifetime, leader index and Pod identities.
			if err := writeVoterObservation(ctx, c, live, previous); err != nil {
				return err
			}
		}
		return waiting
	}
	for pod, index := range health.Indices {
		if index < previous.LeaderIndex {
			return fmt.Errorf("%w: voter %s has not reached observed leader index %d", portworkload.ErrVoterRolloutWaiting, pod, previous.LeaderIndex)
		}
	}
	return nil
}

func observedVoterRevision(sts *appsv1.StatefulSet) bool {
	return sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 && sts.Status.ObservedGeneration >= sts.Generation && sts.Status.UpdateRevision != ""
}

// Shared replacement and correction can encounter mixed revisions in any
// ordinal order. Startup, storage restart and completion require the target.
func observeVoterPods(ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet, action voterDisruption) ([]voterPodObservation, error) {
	if !observedVoterRevision(sts) {
		return nil, fmt.Errorf("voter StatefulSet has not observed the desired voter template")
	}
	if action.target != "" {
		ordinal, ok := resourceidentity.StatefulSetPodOrdinal(sts.Name, action.target)
		if !ok || ordinal >= int64(*sts.Spec.Replicas) {
			return nil, fmt.Errorf("target %s is outside the voter StatefulSet", action.target)
		}
	}
	pods := make([]voterPodObservation, 0, *sts.Spec.Replicas)
	for ordinal := int32(0); ordinal < *sts.Spec.Replicas; ordinal++ {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod, err := resourceapply.ReadVoter(ctx, reader, sts, name)
		if err != nil {
			return nil, err
		}
		if action.pods != nil && (len(action.pods) != int(*sts.Spec.Replicas) || action.pods[ordinal].UID != pod.UID) {
			return nil, fmt.Errorf("voter %s changed after selection", pod.Name)
		}
		observation, err := action.observePod(pod)
		if err != nil {
			return nil, err
		}
		if !action.mixed && !portworkload.AtPublishedRevision(sts, pod) {
			return nil, fmt.Errorf("waiting for the updated revision on voter Pod %s with the published image", pod.Name)
		}
		pods = append(pods, observation)
	}
	return pods, nil
}

func (action voterDisruption) observePod(pod *corev1.Pod) (voterPodObservation, error) {
	if pod.Name == action.target && action.targetUID != "" && (string(pod.UID) != action.targetUID || pod.DeletionTimestamp != nil) {
		return voterPodObservation{}, fmt.Errorf("voter Pod %s changed before activation", pod.Name)
	}
	observation, ready := observeVoterReadiness(pod)
	if (pod.Name != action.target || !action.replacing) && (!ready || pod.DeletionTimestamp != nil) {
		return voterPodObservation{}, fmt.Errorf("waiting for voter Pod %s readiness", pod.Name)
	}
	return observation, nil
}

func observeVoterReadiness(pod *corev1.Pod) (voterPodObservation, bool) {
	observation := voterPodObservation{Name: pod.Name, UID: string(pod.UID)}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			observation.ReadySince = condition.LastTransitionTime
			return observation, true
		}
	}
	return observation, false
}

// Contact age grows without a heartbeat. Save every follower's greatest age
// while waiting so a later decrease proves fresh contact after a restart.
func updateVoterContactBounds(previous *voterRolloutObservation, current map[string]voterFollowerObservation) (bool, error) {
	var waiting error
	changed := false
	for pod, sample := range current {
		before, found := previous.Followers[pod]
		if found && sample.Index > before.Index {
			continue
		}
		oldAge, oldErr := time.ParseDuration(before.LastContact)
		age, err := time.ParseDuration(sample.LastContact)
		comparable := found && oldErr == nil && err == nil && oldAge >= 0 && age >= 0
		if comparable && age < oldAge {
			continue
		}
		if waiting == nil {
			waiting = fmt.Errorf("%w: Autopilot has not refreshed voter %s observation", portworkload.ErrVoterRolloutWaiting, pod)
		}
		if comparable && age > oldAge {
			before.LastContact = sample.LastContact
			previous.Followers[pod] = before
			changed = true
		}
	}
	return changed, waiting
}

func rolloutDigest(value any) string {
	// Only fixed structs, slices and decoded API responses reach this boundary.
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func writeVoterObservation(ctx context.Context, c client.Client, sts *appsv1.StatefulSet, observation voterRolloutObservation) error {
	data, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	updated := sts.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[constants.AnnotationVoterRolloutObservation] = string(data)
	return resourceapply.PatchVoterRollout(ctx, c, sts, updated)
}

func resetVoterObservation(ctx context.Context, c client.Client, sts *appsv1.StatefulSet, reason error) error {
	if sts.Annotations[constants.AnnotationVoterRolloutObservation] != "" {
		updated := sts.DeepCopy()
		delete(updated.Annotations, constants.AnnotationVoterRolloutObservation)
		if err := resourceapply.PatchVoterRollout(ctx, c, sts, updated); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: %w", portworkload.ErrVoterRolloutWaiting, reason)
}
