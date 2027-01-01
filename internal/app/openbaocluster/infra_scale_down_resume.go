package openbaocluster

import (
	"context"
	"fmt"
	"maps"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// handleInterruptedScaleDown returns true when recovery completed or must wait.
func (r *infraReconciler) handleInterruptedScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	observed *appsv1.StatefulSet, desired int32, readReplica bool,
) bool {
	resumed, err := r.resumeRemovedPeerScaleDown(ctx, logger, cluster, observed, desired, readReplica)
	if err != nil {
		logger.Info("Interrupted scale down remains blocked", "statefulset", observed.Name, "readReplica", readReplica, "reason", err.Error())
	}
	return resumed || err != nil
}

// recoverBeforeUpgrade never initiates a removal. When the voter is absent,
// the same recovery checks as an interrupted scale-down must still prove
// the complete retained topology before the count can change.
func (r *infraReconciler) recoverBeforeUpgrade(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (bool, error) {
	published := *sts.Spec.Replicas
	if sts.Status.Replicas > published {
		return true, nil
	}
	members, _, err := r.scaleDownMembers(ctx, logger, cluster)
	switch {
	case err != nil:
		logger.Info("Waiting for the serving voter population", "reason", err.Error())
	case members.HasVoters(sts.Name, published):
		return false, nil
	case sts.Status.Replicas == published && sts.Status.ReadyReplicas >= published-1 &&
		members.HasVoters(sts.Name, published-1):
		// A delayed StatefulSet update can hide removal of the highest ordinal.
		if _, err := r.finishRemovedPeerScaleDown(ctx, logger, cluster, sts, portworkload.RollingInputsFor(cluster).Replicas, false); err != nil {
			logger.Info("Waiting for the previous voter removal before upgrade", "reason", err.Error())
		}
		return true, nil
	default:
		logger.Info("Waiting for Raft voters to match the published workload")
	}
	// A smaller request can arrive before new voters join Raft. Restore
	// their existing mount without granting publication or a count change.
	return true, r.repairVoterMount(ctx, cluster, sts)
}

// resumeRemovedPeerScaleDown only finishes a replica decrement whose victim is
// already absent. It never removes a peer or applies a new workload template.
func (r *infraReconciler) resumeRemovedPeerScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	observed *appsv1.StatefulSet, desired int32, readReplica bool,
) (bool, error) {
	if !cluster.Status.Initialized || observed.Spec.Replicas == nil || desired >= *observed.Spec.Replicas ||
		portworkload.CurrentReplicasReady(observed) {
		return false, nil
	}
	return r.finishRemovedPeerScaleDown(ctx, logger, cluster, observed, desired, readReplica)
}

func (r *infraReconciler) finishRemovedPeerScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	observed *appsv1.StatefulSet, desired int32, readReplica bool,
) (bool, error) {
	reader := r.infraReader()
	cluster, err := r.scaleDownResumeCluster(ctx, cluster, observed.Name, desired, readReplica)
	if err != nil {
		return false, err
	}
	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), sts); err != nil {
		return false, fmt.Errorf("read current workload before scale-down resume: %w", err)
	}
	if !samePoolSnapshot(observed, sts) {
		return false, fmt.Errorf("workload changed before scale-down resume")
	}
	retained, err := scaleDownResumeRetainedPods(ctx, reader, cluster, sts, desired, readReplica)
	if err != nil {
		return false, err
	}
	next := *sts.Spec.Replicas - 1
	victim := fmt.Sprintf("%s-%d", sts.Name, next)
	if err := r.confirmScaleDownResumeMembership(ctx, logger, cluster, victim, retained.roles); err != nil {
		return false, err
	}
	confirmedCluster, err := r.scaleDownResumeCluster(ctx, cluster, sts.Name, desired, readReplica)
	if err != nil {
		return false, err
	}
	// The replica patch protects only the target StatefulSet. Recheck
	// a frozen companion and any pinned Pods after the Raft observations.
	if len(retained.pinned) > 0 {
		current, err := scaleDownResumeRetainedPods(ctx, reader, confirmedCluster, sts, desired, readReplica)
		if err != nil {
			return false, err
		}
		if !samePoolSnapshot(retained.frozen, current.frozen) || !maps.Equal(retained.pinned, current.pinned) {
			return false, fmt.Errorf("frozen publication or Pod identity changed during scale-down observation")
		}
	}
	if err := workloadsvc.PatchReplicas(ctx, r.deps.Kubernetes.Client, sts, next); err != nil {
		return false, err
	}
	logger.Info("Finished interrupted scale-down decrement", "statefulset", sts.Name, "victim", victim, "replicas", next)
	return true, nil
}

func (r *infraReconciler) scaleDownResumeCluster(
	ctx context.Context, observed *openbaov1alpha1.OpenBaoCluster, workloadName string, desired int32, readReplica bool,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	current, err := r.currentScaleDownCluster(ctx, observed, requireSameOperation)
	if err != nil {
		return nil, err
	}
	decision := r.scaleDownDecision(current)
	pool := decision.voter
	if readReplica {
		pool = decision.reader
	} else if pool.skip || pool.name != portworkload.StableVoterStatefulSetName(current) {
		return nil, fmt.Errorf("current voter workload reconciliation is suspended")
	}
	if pool.name != workloadName || pool.replicas != desired {
		return nil, fmt.Errorf("workload no longer matches the current scale-down decision")
	}
	return current, nil
}

// During recovery the live workload determines
// which Pods must still be healthy and present in Raft. Only the highest
// ordinal of the target pool may be missing from the membership.
type scaleDownResumeTopology struct {
	roles  map[string]bool
	frozen *appsv1.StatefulSet
	pinned map[string]types.UID
}

func scaleDownResumeRetainedPods(
	ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster,
	target *appsv1.StatefulSet, desired int32, readReplica bool,
) (*scaleDownResumeTopology, error) {
	if err := validateScaleDownWorkloadIdentity(cluster, target); err != nil {
		return nil, err
	}
	next := *target.Spec.Replicas - 1
	// Raft may still be committing the removal. Keep a majority of the
	// previous voter population when resuming without an acknowledgement.
	if next < 0 || !readReplica && next < *target.Spec.Replicas/2+1 {
		return nil, fmt.Errorf("interrupted scale down requires a retained pre-decrement majority; manual recovery is required")
	}
	t := &scaleDownResumeTopology{roles: make(map[string]bool), pinned: make(map[string]types.UID)}
	if err := t.observeCompanion(ctx, reader, cluster, desired, readReplica); err != nil {
		return nil, err
	}
	if err := t.addReadyPods(ctx, reader, target, next, !readReplica); err != nil {
		return nil, err
	}

	return t, t.checkVictim(ctx, reader, cluster, target, readReplica)
}

func (t *scaleDownResumeTopology) observeCompanion(
	ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, desired int32, readReplica bool,
) error {
	name := resourceidentity.ReadReplicaStatefulSetName(cluster)
	if readReplica {
		name = portworkload.StableVoterStatefulSetName(cluster)
	}
	other := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, other); err != nil {
		// A disabled pool can still have readers until it finishes draining.
		if !readReplica && apierrors.IsNotFound(err) && portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
			return nil
		}
		return fmt.Errorf("read companion workload before scale-down resume: %w", err)
	}
	if err := validateScaleDownWorkloadIdentity(cluster, other); err != nil {
		return err
	}
	count := *other.Spec.Replicas
	if portworkload.ServingReplicas(other) != count || readReplica && other.Status.ReadyReplicas != count {
		return fmt.Errorf("companion workload is not settled for scale-down resume")
	}
	if portworkload.ServingRevision(other) != other.Status.UpdateRevision {
		// Only a published, fully held voter upgrade can wait on a
		// reader decrement. A drain to zero has no reader readiness gate.
		publication, frozen := workloadsvc.FrozenVoterPublicationForReadRecovery(cluster, other)
		if !readReplica || desired < 1 || !frozen || !upgrade.MatchesRollingPublication(cluster, other, publication) {
			return fmt.Errorf("companion revision transition prevents scale-down resume")
		}
		t.frozen = other
	}
	return t.addReadyPods(ctx, reader, other, count, readReplica)
}

// A terminating victim can account for one missing current Pod.
// Pin it also when a frozen upgrade is waiting on this count patch.
func (t *scaleDownResumeTopology) checkVictim(
	ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, readReplica bool,
) error {
	ordinal := *sts.Spec.Replicas - 1
	mixed := portworkload.ServingRevision(sts) != sts.Status.UpdateRevision
	if mixed && (readReplica || sts.Status.ReadyReplicas != ordinal || !workloadsvc.FrozenVoterUpgrade(cluster, sts)) {
		return fmt.Errorf("scale-down target has an unconfirmed version transition")
	}
	deficit := *sts.Spec.Replicas - portworkload.ServingReplicas(sts)
	if deficit < 0 || deficit > 1 {
		return fmt.Errorf("workload current replica deficit is not one terminating scale-down victim")
	}
	if !mixed && deficit == 0 && t.frozen == nil {
		return nil
	}
	pod, err := scaleDownPod(ctx, reader, sts, ordinal)
	if err != nil {
		return err
	}
	if pod.UID == "" || pod.DeletionTimestamp.IsZero() && (deficit > 0 || portworkload.PodReady(pod)) {
		return fmt.Errorf("scale-down victim does not account for the observed replica deficit")
	}
	t.pinned[pod.Name] = pod.UID
	return nil
}

func scaleDownPod(ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet, ordinal int32) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
	if err := reader.Get(ctx, key, pod); err != nil {
		return nil, fmt.Errorf("read Pod %s before scale-down resume: %w", key.Name, err)
	}
	if !resourceownership.IsStatefulSetPod(pod, sts) ||
		pod.Labels[appsv1.StatefulSetRevisionLabel] != portworkload.ServingRevision(sts) {
		return nil, fmt.Errorf("cannot verify the owner or revision of Pod %s", pod.Name)
	}
	return pod, nil
}

func validateScaleDownWorkloadIdentity(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if err := resourceownership.RequireManagedControllerOwnerProof("scale down", sts, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return err
	}
	if sts.UID == "" || sts.ResourceVersion == "" || !sts.DeletionTimestamp.IsZero() ||
		sts.Spec.Replicas == nil || *sts.Spec.Replicas < 0 ||
		sts.Spec.ServiceName != resourceidentity.HeadlessServiceName(cluster) ||
		sts.Status.ObservedGeneration < sts.Generation || (*sts.Spec.Replicas > 0 && portworkload.ServingRevision(sts) == "") ||
		sts.Status.Replicas != *sts.Spec.Replicas {
		return fmt.Errorf("workload identity or observed revision is not current for scale down")
	}
	return nil
}

func (t *scaleDownResumeTopology) addReadyPods(
	ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet, replicas int32,
	voter bool,
) error {
	for ordinal := range replicas {
		pod, err := scaleDownPod(ctx, reader, sts, ordinal)
		if err != nil {
			return err
		}
		if !pod.DeletionTimestamp.IsZero() || !portworkload.PodReady(pod) {
			return fmt.Errorf("retained Pod %s is not ready", pod.Name)
		}
		if t.frozen != nil {
			if pod.UID == "" {
				return fmt.Errorf("retained Pod %s lacks a UID", pod.Name)
			}
			t.pinned[pod.Name] = pod.UID
		}
		t.roles[pod.Name] = voter
	}
	return nil
}
