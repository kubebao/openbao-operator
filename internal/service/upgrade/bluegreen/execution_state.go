package bluegreen

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// ensureExecutionState recovers inputs for operations started by older operators.
// A changed spec is never used to reconstruct an existing workload's population or image.
func (m *Manager) ensureExecutionState(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	status := cluster.Status.BlueGreen
	if status == nil {
		return nil
	}
	if err := checkCommitment(status); err != nil || status.Commitment != nil {
		return err
	}
	if status.Phase == openbaov1alpha1.PhaseIdle {
		core.ClearSettledRollback(status)
		return nil
	}
	return m.recoverLegacyExecution(ctx, cluster)
}

func (m *Manager) recoverLegacyExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	status := cluster.Status.BlueGreen
	if status.GreenReplicas > 0 && status.GreenImage != "" && status.BlueReplicas > 0 {
		return nil
	}
	if status.GreenRevision == "" && status.Phase != openbaov1alpha1.PhaseRestoringReadReplicas {
		return nil
	}

	if err := m.recoverGreenTarget(ctx, cluster); err != nil {
		return err
	}
	if status.Phase == openbaov1alpha1.PhaseRestoringReadReplicas {
		core.PromoteBlueGreenTarget(status)
	}
	if status.BlueReplicas > 0 {
		return nil
	}
	sts, err := m.readExecutionStatefulSet(ctx, cluster, portworkload.StableVoterStatefulSetName(cluster))
	if err == nil {
		status.BlueReplicas = *sts.Spec.Replicas
		return nil
	}
	if apierrors.IsNotFound(err) && upgrade.RecoveryForPhase(status.Phase) == upgrade.CompleteTarget {
		// Blue may already be deleted. These phases cannot invoke consensus repair.
		return nil
	}
	return fmt.Errorf("recover Blue replica count: %w", err)
}

func greenTargetRevision(status *openbaov1alpha1.BlueGreenStatus) string {
	// Read replica restoration starts after Green has become Blue.
	if status.Phase == openbaov1alpha1.PhaseRestoringReadReplicas {
		return status.BlueRevision
	}
	return status.GreenRevision
}

func (m *Manager) recoverGreenTarget(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	status := cluster.Status.BlueGreen
	// Cleanup only needs the original membership bound and revision. A
	// successful executor with today's smaller count cannot retire all data.
	if status.GreenReplicas > 0 && (status.GreenImage != "" || status.Phase == openbaov1alpha1.PhaseRollbackCleanup) {
		return nil
	}
	revision := greenTargetRevision(status)
	sts, err := m.readExecutionStatefulSet(ctx, cluster, cluster.Name+"-"+revision)
	if apierrors.IsNotFound(err) && status.Phase == openbaov1alpha1.PhaseDeployingGreen {
		// Leave a changed target intact for the drift check or a manual rollback.
		if revision == upgrade.RequestedGreenRevision(&cluster.Spec) {
			status.GreenImage = resourceidentity.OpenBaoSpecImage(cluster)
			status.GreenVersion = cluster.Spec.Version
			status.GreenReplicas = cluster.Spec.Replicas
		}
		if status.GreenReplicas > 0 {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("recover Green target: %w", err)
	}
	if sts.Spec.Template.Labels[constants.LabelOpenBaoRevision] != revision ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return fmt.Errorf("recover Green target: StatefulSet %s does not identify this cluster and revision", sts.Name)
	}
	if status.GreenReplicas > 0 && status.GreenReplicas != *sts.Spec.Replicas {
		return fmt.Errorf("recover Green target: replica count changed on StatefulSet %s", sts.Name)
	}
	status.GreenReplicas = *sts.Spec.Replicas
	status.GreenImage = portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec)
	if status.GreenImage == "" {
		return fmt.Errorf("recover Green target: StatefulSet %s has no OpenBao image", sts.Name)
	}
	return nil
}

// Older controllers could store a registration label as GreenVersion. Trust
// the saved target or current request only if it identifies the promoted set.
func (m *Manager) promotedVersion(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	status := cluster.Status.BlueGreen
	revision := greenTargetRevision(status)
	if revision == "" {
		return "", nil
	}
	if status.Commitment != nil {
		return status.GreenVersion, nil
	}
	if status.GreenVersion != "" {
		// If spec.image was omitted, recovery fills GreenImage from the
		// StatefulSet, but the revision still hashes the empty image field.
		for _, image := range []string{status.GreenImage, ""} {
			if revision == portworkload.OpenBaoClusterRevision(status.GreenVersion, image, status.GreenReplicas) {
				return status.GreenVersion, nil
			}
		}
	}
	if revision == upgrade.RequestedGreenRevision(&cluster.Spec) {
		return cluster.Spec.Version, nil
	}

	sts, pods, err := m.readPromotedVoters(ctx, cluster, revision)
	if err != nil || sts == nil {
		return "", err
	}
	return promotedVoterVersion(ctx, sts, pods, func(ctx context.Context, name string) (string, error) {
		return raftops.ReadClusterPodVersion(ctx, m.executionReader(), cluster, name)
	})
}

func (m *Manager) readPromotedVoters(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, revision string) (*appsv1.StatefulSet, []corev1.Pod, error) {
	sts, err := m.readExecutionStatefulSet(ctx, cluster, cluster.Name+"-"+revision)
	if err != nil {
		return nil, nil, client.IgnoreNotFound(err)
	}
	if !ownedPool(cluster, sts, revision) {
		return nil, nil, nil
	}
	var pods corev1.PodList
	selector := client.MatchingLabels(resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, revision))
	if err := m.executionReader().List(ctx, &pods, client.InNamespace(cluster.Namespace), selector); err != nil {
		return nil, nil, fmt.Errorf("list promoted voters: %w", err)
	}
	return sts, pods.Items, nil
}

func promotedVoterVersion(
	ctx context.Context, sts *appsv1.StatefulSet, pods []corev1.Pod, readVersion func(context.Context, string) (string, error),
) (string, error) {
	var version string
	for i := range pods {
		pod := &pods[i]
		label := pod.Labels[portopenbao.LabelVersion]
		if label == "" || pod.DeletionTimestamp != nil || pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) {
			continue
		}
		// A hyphen can introduce a prerelease or represent a build separator.
		// Only the server can distinguish those versions from the same label.
		reported := label
		if strings.Contains(label, "-") {
			// Earlier reads must not consume the next voter's timeout.
			readCtx, cancel := context.WithTimeout(ctx, portopenbao.DefaultRequestTimeout)
			full, err := readVersion(readCtx, pod.Name)
			cancel()
			if err != nil {
				return "", err
			}
			if !portopenbao.MatchesVersionLabel(label, full) {
				return "", nil
			}
			reported = full
		}
		if _, err := semver.Parse(reported); err != nil || (version != "" && !semver.SameVersion(version, reported)) {
			return "", nil
		}
		version = reported
	}
	return version, nil
}

func (m *Manager) executionReader() client.Reader {
	if m.reader != nil {
		return m.reader
	}
	return m.client
}

func (m *Manager) readExecutionStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) (*appsv1.StatefulSet, error) {
	reader := m.executionReader()
	if reader == nil {
		return nil, fmt.Errorf("StatefulSet reader is not configured")
	}
	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, sts); err != nil {
		return nil, err
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 {
		return nil, fmt.Errorf("StatefulSet %s has no positive replica count", name)
	}
	return sts, nil
}

// Recheck the accepted execution and reservation after observing the candidate
// and before starting work. Kubernetes writes to separate objects can race.
func (m *Manager) checkLiveExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.executionReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return fmt.Errorf("read accepted BlueGreen execution: %w", err)
	}
	return checkExecution(cluster, live)
}

func checkExecution(cluster, live *openbaov1alpha1.OpenBaoCluster) error {
	if err := upgrade.CheckGreenReservation(cluster, live); err != nil {
		return err
	}
	if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) ||
		!live.Status.OperationLock.SameReservation(cluster.Status.OperationLock) || !upgrade.SameStrategyState(&cluster.Status, &live.Status) {
		return fmt.Errorf("the BlueGreen execution or reservation changed before starting work")
	}
	return nil
}
