package upgrade

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const ReasonUpgradeStrategyTransitionBlocked = "UpgradeStrategyTransitionBlocked"

// StrategyTransitionManager accepts upgrade strategy changes only after the
// current workload and every long-running operation have reached steady state.
type StrategyTransitionManager struct {
	reader client.Reader
}

// NewStrategyTransitionManager creates the strategy transition safety manager.
func NewStrategyTransitionManager(reader client.Reader) *StrategyTransitionManager {
	return &StrategyTransitionManager{reader: reader}
}

// Reconcile initializes strategy tracking and accepts safe idle transitions.
func (m *StrategyTransitionManager) Reconcile(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	if cluster == nil || m.reader == nil {
		return recon.Result{}, nil
	}

	desired := portworkload.DesiredStrategy(cluster)
	if cluster.Status.AcceptedUpgradeStrategy == "" {
		inferred, err := m.inferCurrentStrategy(ctx, cluster)
		if err != nil {
			return recon.Result{}, operatorerrors.WithReason(
				ReasonUpgradeStrategyTransitionBlocked,
				operatorerrors.WrapTransientKubernetesAPI(err),
			)
		}
		cluster.Status.AcceptedUpgradeStrategy = inferred
		logger.Info("Initialized accepted upgrade strategy", "acceptedStrategy", inferred)
	}

	accepted := cluster.Status.AcceptedUpgradeStrategy
	// An existing installation keeps the routing decision made by the
	// previous operator, including a cutover already in cleanup.
	if err := m.adoptServingPool(ctx, cluster); err != nil {
		return recon.Result{}, blockedStrategyTransition(err)
	}
	if desired == accepted {
		return recon.Result{}, nil
	}

	// Keep the previously accepted manager running until any active operation
	// completes. EffectiveStrategy ensures the requested strategy cannot take
	// over mid-operation.
	if hasActiveClusterOperation(&cluster.Status) || BlueGreenCompletionVersion(cluster) != "" {
		logger.Info(
			"Deferring requested upgrade strategy change until the active operation completes",
			"acceptedStrategy", accepted,
			"requestedStrategy", desired,
		)
		return recon.Result{}, nil
	}

	// Older writers could retain a rollback timer after discarding Green.
	// Strategy selection runs before the BlueGreen workflow, so it must
	// also recognize a settled rollback.
	core.ClearSettledRollback(cluster.Status.BlueGreen)
	if err := validateIdleStrategyTransitionStatus(cluster, desired); err != nil {
		return recon.Result{}, blockedStrategyTransition(err)
	}
	activeStatefulSet, err := m.validateSteadyWorkload(ctx, cluster)
	if err != nil {
		return recon.Result{}, blockedStrategyTransition(err)
	}
	if desired == openbaov1alpha1.UpdateStrategyBlueGreen {
		if err := validateBlueGreenTransitionPrerequisites(cluster); err != nil {
			return recon.Result{}, blockedStrategyTransition(err)
		}
	}

	normalizeStrategyTransitionStatus(cluster, desired, activeStatefulSet)
	cluster.Status.AcceptedUpgradeStrategy = desired
	logger.Info(
		"Accepted idle upgrade strategy change",
		"previousStrategy", accepted,
		"acceptedStrategy", desired,
		"statefulSet", activeStatefulSet.Name,
	)

	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

// An existing execution can be between releasing its lock and saving
// the terminal status. Let the workflow resume before adopting the pool.
func (m *StrategyTransitionManager) adoptServingPool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	status := &cluster.Status
	if status.CurrentVersion == "" || status.ServingVoters() != nil {
		return nil
	}
	bg := status.BlueGreen
	if (bg == nil && status.AcceptedUpgradeStrategy != openbaov1alpha1.UpdateStrategyRollingUpdate) || (bg != nil && bg.Commitment != nil) {
		return nil
	}
	if _, err := AdoptLegacyBlue(ctx, m.reader, cluster); err != nil {
		return err
	}
	pool := portworkload.ServingVoterPool(status)
	status.SetServingVoters(&pool)
	return nil
}

// AdoptLegacyBlue recovers the revision and image together when an older
// Idle record cannot distinguish the original name from missing status.
// A recorded serving identity always wins, including the original name.
func AdoptLegacyBlue(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	status := &cluster.Status
	bg := status.BlueGreen
	if bg == nil || !idleGreen(bg) || status.ServingVoters() != nil || portworkload.ServingVoterPool(status) != (openbaov1alpha1.VoterPoolIdentity{}) {
		return nil, nil
	}
	set, err := resourceownership.DiscoverVoters(ctx, reader, cluster)
	if err != nil {
		return nil, err
	}
	if set == nil {
		return nil, fmt.Errorf("no voter StatefulSet confirms the legacy serving pool")
	}
	image := strings.TrimSpace(portworkload.OpenBaoContainerImage(&set.Spec.Template.Spec))
	if image == "" {
		return nil, fmt.Errorf("no OpenBao image in voter StatefulSet %s", set.Name)
	}
	bg.BlueRevision, bg.BlueImage = set.Spec.Template.Labels[constants.LabelOpenBaoRevision], image
	return set, nil
}

func blockedStrategyTransition(err error) error {
	return operatorerrors.WithReason(
		ReasonUpgradeStrategyTransitionBlocked,
		operatorerrors.WrapTransientClusterState(err),
	)
}

func (m *StrategyTransitionManager) inferCurrentStrategy(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (openbaov1alpha1.UpdateStrategyType, error) {
	if cluster.Status.BlueGreen != nil {
		return openbaov1alpha1.UpdateStrategyBlueGreen, nil
	}

	set, err := resourceownership.SoleVoterSet(ctx, m.reader, cluster)
	if err != nil {
		return "", err
	}
	if set == nil {
		return portworkload.DesiredStrategy(cluster), nil
	}
	if !resourceownership.IsVoterSet(cluster, set) {
		return "", fmt.Errorf("cannot infer strategy from unverified voter StatefulSet %s", set.Name)
	}
	if set.Name != cluster.Name {
		return openbaov1alpha1.UpdateStrategyBlueGreen, nil
	}
	return openbaov1alpha1.UpdateStrategyRollingUpdate, nil
}

func hasActiveClusterOperation(status *openbaov1alpha1.OpenBaoClusterStatus) bool {
	if status == nil {
		return false
	}
	if status.OperationLock != nil || status.Upgrade != nil || status.RollingPreparation() != nil {
		return true
	}
	if !idleGreen(status.BlueGreen) {
		return true
	}
	return status.BreakGlass != nil && status.BreakGlass.Active
}

func validateIdleStrategyTransitionStatus(
	cluster *openbaov1alpha1.OpenBaoCluster,
	desired openbaov1alpha1.UpdateStrategyType,
) error {
	if err := validateSteadyCluster(&cluster.Spec, &cluster.Status); err != nil {
		return err
	}
	if err := validateIdleOperations(&cluster.Status); err != nil {
		return err
	}
	if PendingRequests(cluster) != (openbaov1alpha1.UpgradeRequestConfig{}) {
		return fmt.Errorf("finish or clear pending spec.upgrade.requests before changing spec.upgrade.strategy")
	}
	if desired := portworkload.DesiredReaders(cluster.Spec.ReadReplicas); desired > 0 {
		if cluster.Status.ReadReplicas == nil {
			return fmt.Errorf("wait for read replica status before changing spec.upgrade.strategy")
		}
		if cluster.Status.ReadReplicas.ReadyReplicas != desired {
			return fmt.Errorf(
				"wait for read replicas to become ready before changing spec.upgrade.strategy: ready=%d desired=%d",
				cluster.Status.ReadReplicas.ReadyReplicas,
				desired,
			)
		}
	}
	if desired != openbaov1alpha1.UpdateStrategyRollingUpdate && desired != openbaov1alpha1.UpdateStrategyBlueGreen {
		return fmt.Errorf("unsupported requested upgrade strategy %q", desired)
	}
	return nil
}

func validateSteadyCluster(spec *openbaov1alpha1.OpenBaoClusterSpec, status *openbaov1alpha1.OpenBaoClusterStatus) error {
	if !status.Initialized {
		return fmt.Errorf("finish cluster initialization before changing spec.upgrade.strategy")
	}
	if status.Phase != openbaov1alpha1.ClusterPhaseRunning {
		return fmt.Errorf("wait for status.phase=Running before changing spec.upgrade.strategy; current phase is %q", status.Phase)
	}
	if strings.TrimSpace(status.CurrentVersion) != strings.TrimSpace(spec.Version) {
		return fmt.Errorf(
			"finish or recover the current version transition before changing spec.upgrade.strategy: status.currentVersion=%q spec.version=%q",
			status.CurrentVersion,
			spec.Version,
		)
	}
	if status.ReadyReplicas != spec.Replicas {
		return fmt.Errorf(
			"wait for all voter replicas to become ready before changing spec.upgrade.strategy: ready=%d desired=%d",
			status.ReadyReplicas,
			spec.Replicas,
		)
	}
	if available := meta.FindStatusCondition(status.Conditions, string(openbaov1alpha1.ConditionAvailable)); available == nil || available.Status != metav1.ConditionTrue {
		return fmt.Errorf("wait for the Available condition to become True before changing spec.upgrade.strategy")
	}
	if degraded := meta.FindStatusCondition(status.Conditions, string(openbaov1alpha1.ConditionDegraded)); degraded != nil && degraded.Status == metav1.ConditionTrue && degraded.Reason != ReasonUpgradeStrategyTransitionBlocked {
		return fmt.Errorf("resolve the Degraded condition before changing spec.upgrade.strategy")
	}
	if status.Workload != nil && status.Workload.LastError != nil {
		return fmt.Errorf("resolve the workload controller error before changing spec.upgrade.strategy")
	}
	return nil
}

func validateIdleOperations(status *openbaov1alpha1.OpenBaoClusterStatus) error {
	if status.Upgrade != nil {
		return fmt.Errorf("finish or recover the rolling upgrade before changing spec.upgrade.strategy")
	}
	if status.OperationLock != nil {
		return fmt.Errorf(
			"wait for the %s operation lock held by %q to clear before changing spec.upgrade.strategy",
			status.OperationLock.Operation,
			status.OperationLock.Holder,
		)
	}
	if status.BreakGlass != nil && status.BreakGlass.Active {
		return fmt.Errorf("recover the cluster from safe mode before changing spec.upgrade.strategy")
	}
	return validateIdleBlueGreenStatus(status.BlueGreen)
}

func validateIdleBlueGreenStatus(status *openbaov1alpha1.BlueGreenStatus) error {
	if status == nil {
		return nil
	}
	if status.Phase != "" && status.Phase != openbaov1alpha1.PhaseIdle {
		return fmt.Errorf("finish or recover the blue/green phase %q before changing spec.upgrade.strategy", status.Phase)
	}
	if strings.TrimSpace(status.GreenRevision) != "" {
		return fmt.Errorf("remove the Green revision before changing spec.upgrade.strategy")
	}
	if status.StartTime != nil || status.RollbackStartTime != nil || status.ManualPromotionRequired {
		return fmt.Errorf("finish the blue/green promotion or rollback before changing spec.upgrade.strategy")
	}
	if status.JobFailureCount != 0 || strings.TrimSpace(status.LastJobFailure) != "" {
		return fmt.Errorf("recover the blue/green job failure state before changing spec.upgrade.strategy")
	}
	return nil
}

func validateBlueGreenTransitionPrerequisites(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Spec.Upgrade == nil {
		return fmt.Errorf("spec.upgrade is required when switching to BlueGreen")
	}
	if strings.TrimSpace(resolveUpgradeJWTAuthRole(cluster)) == "" {
		return fmt.Errorf(
			"switching to BlueGreen requires spec.upgrade.jwtAuthRole or the default role from spec.selfInit.oidc bootstrap",
		)
	}
	if _, err := resolveUpgradeExecutorImage(cluster, ""); err != nil {
		return fmt.Errorf("resolve BlueGreen upgrade executor image: %w", err)
	}
	return nil
}

func (m *StrategyTransitionManager) validateSteadyWorkload(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (*appsv1.StatefulSet, error) {
	active, err := resourceownership.SoleVoterSet(ctx, m.reader, cluster)
	if err != nil {
		return nil, err
	}
	activeName := portworkload.StableVoterStatefulSetName(cluster)
	if active == nil || active.Name != activeName || !resourceownership.IsVoterSet(cluster, active) {
		return nil, fmt.Errorf("active voter StatefulSet %s/%s was not found", cluster.Namespace, activeName)
	}
	// A deferred promotion deliberately keeps the healthy voters on
	// currentRevision. Returning to BlueGreen does not need a rollout.
	reversing := portworkload.DesiredStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen &&
		portworkload.SettledVoterPromotion(cluster, active)
	if err := validateStatefulSetSteady(cluster.Spec.Replicas, active, reversing); err != nil {
		return nil, err
	}
	if err := m.validateVoterPodsSteady(ctx, cluster, active, reversing); err != nil {
		return nil, err
	}
	if err := m.validateNoPVCResizePending(ctx, cluster); err != nil {
		return nil, err
	}
	return active, nil
}

func validateStatefulSetSteady(desired int32, sts *appsv1.StatefulSet, reversing bool) error {
	if !portworkload.CurrentReplicasReady(sts) || *sts.Spec.Replicas != desired {
		return fmt.Errorf("wait for voter StatefulSet %s to finish scaling or restarting before changing spec.upgrade.strategy", sts.Name)
	}
	if strings.TrimSpace(sts.Status.CurrentRevision) == "" {
		return fmt.Errorf("wait for voter StatefulSet %s to report its current revision before changing spec.upgrade.strategy", sts.Name)
	}
	if reversing {
		return nil
	}
	if sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType &&
		(sts.Status.UpdatedReplicas != desired || sts.Status.CurrentRevision != sts.Status.UpdateRevision) {
		return fmt.Errorf("wait for voter StatefulSet %s revisions to converge before changing spec.upgrade.strategy", sts.Name)
	}
	if sts.Spec.UpdateStrategy.RollingUpdate != nil &&
		sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil &&
		*sts.Spec.UpdateStrategy.RollingUpdate.Partition != 0 {
		return fmt.Errorf("wait for voter StatefulSet %s rolling partition to reach zero before changing spec.upgrade.strategy", sts.Name)
	}
	return nil
}

func (m *StrategyTransitionManager) validateVoterPodsSteady(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	active *appsv1.StatefulSet,
	reversing bool,
) error {
	currentControllerRevision := active.Status.CurrentRevision
	pods := &corev1.PodList{}
	if err := m.reader.List(
		ctx,
		pods,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(resourceidentity.VoterPodSelectorLabels(cluster)),
	); err != nil {
		return fmt.Errorf("list voter pods: %w", err)
	}
	if pods.Continue != "" || (pods.RemainingItemCount != nil && *pods.RemainingItemCount != 0) || len(pods.Items) != int(cluster.Spec.Replicas) {
		return fmt.Errorf(
			"wait for exactly %d active voter pods before changing spec.upgrade.strategy; found %d",
			cluster.Spec.Replicas,
			len(pods.Items),
		)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !resourceownership.IsStatefulSetPod(pod, active) {
			return fmt.Errorf("remove non-active voter pod %s before changing spec.upgrade.strategy", pod.Name)
		}
		if pod.DeletionTimestamp != nil || !portworkload.PodReady(pod) {
			return fmt.Errorf("wait for voter pod %s to become Ready before changing spec.upgrade.strategy", pod.Name)
		}
		if reversing && !portworkload.MatchesPromotedVoter(active, pod) {
			return fmt.Errorf("wait for voter pod %s to match the promoted StatefulSet and image before returning to BlueGreen", pod.Name)
		}
		if revision := strings.TrimSpace(pod.Labels[appsv1.ControllerRevisionHashLabelKey]); revision != strings.TrimSpace(currentControllerRevision) {
			return fmt.Errorf("wait for voter pod %s to converge on current controller revision %q before changing spec.upgrade.strategy", pod.Name, currentControllerRevision)
		}
	}
	return nil
}

func (m *StrategyTransitionManager) validateNoPVCResizePending(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := m.reader.List(ctx, pvcs, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.Labels(cluster))); err != nil {
		return fmt.Errorf("list managed PVCs: %w", err)
	}
	for i := range pvcs.Items {
		for _, condition := range pvcs.Items[i].Status.Conditions {
			if condition.Type == corev1.PersistentVolumeClaimFileSystemResizePending && condition.Status == corev1.ConditionTrue {
				return fmt.Errorf("finish the filesystem resize for PVC %s before changing spec.upgrade.strategy", pvcs.Items[i].Name)
			}
		}
	}
	return nil
}

func normalizeStrategyTransitionStatus(
	cluster *openbaov1alpha1.OpenBaoCluster,
	desired openbaov1alpha1.UpdateStrategyType,
	activeStatefulSet *appsv1.StatefulSet,
) {
	cluster.Status.Upgrade = nil
	if state := cluster.Status.ControllerState; state != nil {
		state.RolledBackRevision = ""
	}
	pool := &openbaov1alpha1.VoterPoolIdentity{
		Revision:           strings.TrimSpace(activeStatefulSet.Spec.Template.Labels[constants.LabelOpenBaoRevision]),
		ControllerRevision: strings.TrimSpace(activeStatefulSet.Status.CurrentRevision),
	}
	if desired == openbaov1alpha1.UpdateStrategyBlueGreen {
		image := portworkload.OpenBaoContainerImage(&activeStatefulSet.Spec.Template.Spec)
		if portworkload.SettledVoterPromotion(cluster, activeStatefulSet) {
			// validateVoterPodsSteady matched every voter against this
			// reference. The held template may never have run.
			image = portworkload.PromotedVoterImage(activeStatefulSet)
		}
		if cluster.Status.BlueGreen == nil {
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{}
		}
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle
		cluster.Status.BlueGreen.BlueRevision = pool.Revision
		cluster.Status.BlueGreen.BlueImage = strings.TrimSpace(image)
	}
	// Capture the exact revision in both directions. The StatefulSet name
	// survives later rolling replacements that change how new voters join.
	if bg := cluster.Status.BlueGreen; bg != nil {
		bg.BlueControllerRevision = pool.ControllerRevision
	}
	cluster.Status.SetServingVoters(pool)
	core.ResetBlueGreenTransientState(cluster.Status.BlueGreen)
}
