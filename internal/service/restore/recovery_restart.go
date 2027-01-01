package restore

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RecoveryClient contains the authenticated operations required by Resume.
type RecoveryClient interface {
	ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error)
	StepDownLeader(context.Context) error
}

// RecoveryClientFactory connects directly to a named Pod using operator credentials.
type RecoveryClientFactory func(context.Context, *api.OpenBaoCluster, string) (RecoveryClient, error)

// ApplyRetainedTargetHandoff switches the recorded StatefulSet to OnDelete,
// writes the managed ConfigMap and updates the Pod template. Resume uses
// the returned config hash to decide whether to restart the Pod.
type ApplyRetainedTargetHandoff func(ctx context.Context, cluster *api.OpenBaoCluster, statefulSetUID types.UID) (configHash string, err error)

// Check the target and executor even when a previous pass removed the hold.
func (m *Manager) checkResumePrerequisites(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	if err := verifyRestoreHandoff(cluster); err != nil {
		return recoveryBlocked("%s; use Abandon for administrator recovery", err)
	}
	if cluster.Spec.Paused || cluster.DeletionTimestamp != nil {
		return recoveryBlocked("Target is paused or deleting. Use Abandon for administrator recovery")
	}
	execution := request.Status.Execution
	if execution == nil || execution.JobUID == "" {
		return recoveryBlocked("Executor identity is unbound; use Abandon for administrator recovery")
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: request.Namespace, Name: execution.JobName, UID: execution.JobUID}}
	pending, err := m.restoreExecutorPending(ctx, job)
	if err != nil {
		return err
	}
	if pending != "" {
		return recoveryBlocked("%s", pending)
	}
	return nil
}

// restartAcknowledgedTarget keeps the hold and lock until every recorded Pod has
// a ready replacement. Fresh retained targets first receive the normal workload
// configuration. The administrator remains responsible for process fencing.
func (m *Manager) restartAcknowledgedTarget(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) (bool, error) {
	if err := m.checkResumePrerequisites(ctx, request, cluster); err != nil {
		return false, err
	}
	restart := request.Status.Restart
	handoff := request.Status.Target != nil && cluster.Annotations[constants.AnnotationRestoreOrigin] == string(request.UID)

	// Completion records the last observation. While we still own the hold,
	// recheck the lock, replacements and membership before releasing it.
	// An absent hold after the patch committed needs only lock cleanup.
	if restart != nil && restart.CompletedAt != nil && !handoff && cluster.Annotations[constants.AnnotationRestoreHold] == "" {
		return true, nil
	}

	if cluster.Annotations[constants.AnnotationRestoreHold] != restoreExecutionOperationID(request) ||
		!restoreOperationLock(request).IsHeldBy(cluster.Status.OperationLock) {
		return false, recoveryBlocked("managed Resume requires the original held, locked, unpaused target; use Abandon for administrator recovery")
	}
	configHash, err := m.applyRecoveryWorkload(ctx, request, cluster, handoff)
	if err != nil {
		return false, err
	}
	pods, err := m.recoveryPods(ctx, cluster)
	if err != nil {
		return false, err
	}
	// A controller crash between the ConfigMap and template writes can leave a
	// replacement on the old template. Resume already recorded authenticated
	// membership before preparing this single-voter target, so replace that Pod
	// even if its old configuration cannot start. Never touch a replacement pool.
	if configHash != "" && len(pods) == 1 && pods[0].Annotations[constants.AnnotationConfigHash] != configHash {
		if pods[0].Name != restart.Pods[0].Name || metav1.GetControllerOf(&pods[0]).UID != restart.Pods[0].StatefulSetUID {
			return false, recoveryBlocked("workload identity changed during Resume; use Abandon")
		}
		return false, m.restartRecoveryPod(ctx, &pods[0], 0, 1, func() error {
			return m.checkRestartTarget(ctx, request, cluster)
		})
	}
	if err := checkRecoveryPods(pods, restart); err != nil {
		return false, err
	}

	session, err := m.openRecoverySession(ctx, cluster)
	if err != nil {
		return false, err
	}

	// Recheck Raft after login or a previous write, and the Kubernetes
	// identities after the Raft call. None of these reads fence an election.
	checkRestart := func() error {
		if err := session.checkMembership(ctx, cluster, pods); err != nil {
			return err
		}
		if err := m.confirmRecoveryPods(ctx, cluster, restart, pods); err != nil {
			return err
		}
		return m.checkRestartTarget(ctx, request, cluster)
	}
	if restart == nil {
		if err := checkRestart(); err != nil {
			return false, err
		}
		return false, m.recordRecoveryRestart(ctx, request, pods)
	}

	// Select against the observed membership. Confirm it again at the action.
	if err := session.checkMembership(ctx, cluster, pods); err != nil {
		return false, err
	}
	candidate, replaced := nextRecoveryPod(pods, restart, session.active)
	if candidate == nil {
		if err := checkRestart(); err != nil {
			return false, err
		}
		if restart.CompletedAt != nil {
			return true, nil
		}
		before := request.DeepCopy()
		now := metav1.Now()
		request.Status.Restart.CompletedAt = &now
		return false, m.patchStatus(ctx, request, before)
	}

	if candidate.Name == session.active && cluster.Spec.Replicas > 1 {
		session.client, err = m.recoveryClientFor(ctx, cluster, candidate.Name)
		if err != nil {
			return false, err
		}
		if err := checkRestart(); err != nil {
			return false, err
		}
		err = session.client.StepDownLeader(ctx)
		return false, &recoveryIssue{reason: ReasonRecoveryRestarting,
			message: fmt.Sprintf("Waiting for leader %s to step down; %d/%d Pods replaced and ready", candidate.Name, replaced, len(pods)), cause: err}
	}

	return false, m.restartRecoveryPod(ctx, candidate, replaced, len(pods), checkRestart)
}

// nextRecoveryPod selects a remaining standby first. checkRecoveryPods
// has matched each observed Pod to the original pool and ordinal.
func nextRecoveryPod(pods []corev1.Pod, restart *api.RestoreRestartStatus, leader string) (*corev1.Pod, int) {
	var candidate *corev1.Pod
	replaced := 0
	for i, original := range restart.Pods {
		if pods[i].UID != original.UID {
			replaced++
			continue
		}
		if candidate == nil || candidate.Name == leader {
			candidate = &pods[i]
		}
	}
	return candidate, replaced
}

// The executor and Raft checks can span an election or a controller upgrade.
// Recheck the target and the administrator's request at the point of action.
func (m *Manager) checkRestartTarget(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	live, err := m.readLockedTarget(ctx, request, cluster)
	if err != nil {
		return err
	}
	if err = verifyRestoreHandoff(live); err != nil {
		return recoveryBlocked("%s; use Abandon for administrator recovery", err)
	}
	if live.ResourceVersion != cluster.ResourceVersion {
		return recoveryBlocked("Restore target changed during restart checks. Waiting for a fresh observation.")
	}
	return m.checkRequest(ctx, request)
}

func (m *Manager) restartRecoveryPod(ctx context.Context, candidate *corev1.Pod,
	replaced, total int, checkRestart func() error,
) error {
	if err := checkRestart(); err != nil {
		return err
	}
	// Maintenance prevents the termination hook from removing this Raft member.
	// Keep normal management held so its maintenance reconciler cannot undo this.
	before := candidate.DeepCopy()

	if candidate.Annotations == nil {
		candidate.Annotations = make(map[string]string)
	}
	candidate.Annotations[constants.AnnotationMaintenance] = "true"

	if err := m.client.Patch(ctx, candidate, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if err := checkRestart(); err != nil {
		return err
	}
	err := m.client.Delete(ctx, candidate, client.Preconditions{UID: &candidate.UID, ResourceVersion: &candidate.ResourceVersion})
	return &recoveryIssue{reason: ReasonRecoveryRestarting,
		message: fmt.Sprintf("Restarting Pod %s; %d/%d Pods replaced and ready", candidate.Name, replaced, total), cause: client.IgnoreNotFound(err)}
}

type restorePool struct {
	name     string
	replicas int32
}

// Keep the pre-commit check and managed Resume on the same pool names and counts.
// Resume visits voters first because membership checks use their position.
func restorePools(cluster *api.OpenBaoCluster) [2]restorePool {
	var readers int32
	if cluster.Spec.ReadReplicas != nil {
		readers = cluster.Spec.ReadReplicas.Replicas
	}
	return [2]restorePool{
		{portworkload.StableVoterStatefulSetName(cluster), cluster.Spec.Replicas},
		{resourceidentity.ReadReplicaStatefulSetName(cluster), readers},
	}
}

func (p restorePool) matches(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return metav1.IsControlledBy(sts, cluster) && sts.DeletionTimestamp == nil &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas == p.replicas
}

func (m *Manager) recoveryPods(ctx context.Context, cluster *api.OpenBaoCluster) ([]corev1.Pod, error) {
	if cluster.Spec.Replicas < 1 {
		return nil, recoveryBlocked("managed Resume requires a nonempty voter pool")
	}
	var pods []corev1.Pod
	for _, pool := range restorePools(cluster) {
		if pool.replicas < 1 {
			continue
		}
		sts := &appsv1.StatefulSet{}
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: pool.name}, sts); err != nil {
			return nil, err
		}
		if !pool.matches(cluster, sts) {
			return nil, recoveryBlocked("workload %s is not the stable target pool", pool.name)
		}
		for i := int32(0); i < pool.replicas; i++ {
			pod := &corev1.Pod{}
			if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf("%s-%d", pool.name, i)}, pod); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, &recoveryIssue{reason: ReasonRecoveryWaitingForPod,
						message: fmt.Sprintf("Waiting for workload Pod %s-%d to exist; inspect its StatefulSet and scheduling events", pool.name, i)}
				}
				return nil, err
			}
			if pod.UID == "" || !metav1.IsControlledBy(pod, sts) {
				return nil, recoveryBlocked("workload Pod %s is not owned by the target StatefulSet", pod.Name)
			}
			pods = append(pods, *pod)
		}
	}

	return pods, nil
}

func recoveryLeader(cluster *api.OpenBaoCluster, pods []corev1.Pod, membership *portopenbao.RaftConfigurationResponse) (string, error) {
	if membership == nil {
		return "", fmt.Errorf("target returned no Raft membership")
	}
	// Every additional voter can change quorum. A nonvoting follower
	// outside the workload does not affect it.
	isVoter := make(map[string]bool, len(membership.Config.Servers))
	leader := ""
	voters := 0
	for _, server := range membership.Config.Servers {
		if _, seen := isVoter[server.NodeID]; seen || server.NodeID == "" {
			return "", fmt.Errorf("target Raft membership has a missing or duplicate node ID")
		}
		isVoter[server.NodeID] = server.Voter
		if server.Voter {
			voters++
		}
		if server.Leader {
			if leader != "" || !server.Voter {
				return "", fmt.Errorf("target Raft membership has an invalid leader")
			}
			leader = server.NodeID
		}
	}
	if voters != int(cluster.Spec.Replicas) {
		return "", fmt.Errorf("target Raft membership has %d voters, expected %d", voters, cluster.Spec.Replicas)
	}
	for i := range pods {
		if voter, ok := isVoter[pods[i].Name]; !ok || voter != (i < voters) {
			return "", fmt.Errorf("workload Pod %s does not have its expected Raft membership", pods[i].Name)
		}
	}
	if leader == "" {
		return "", fmt.Errorf("target Raft membership has no workload leader")
	}
	return leader, nil
}

func checkRecoveryPods(pods []corev1.Pod, restart *api.RestoreRestartStatus) error {
	replaced := 0
	if restart != nil {
		if len(pods) != len(restart.Pods) {
			return recoveryBlocked("workload topology changed during Resume; restore the topology or use Abandon")
		}
		for i, original := range restart.Pods {
			owner := metav1.GetControllerOf(&pods[i])
			if pods[i].Name != original.Name || owner.UID != original.StatefulSetUID {
				return recoveryBlocked("workload identity changed during Resume; use Abandon")
			}
			if pods[i].UID != original.UID {
				replaced++
			}
		}
	}
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || !slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		}) {
			message := "Waiting for Pod " + pod.Name + " to become Ready; inspect Pod events, unseal access, and readiness probes"
			if restart != nil {
				message += fmt.Sprintf(" (%d/%d Pods replaced)", replaced, len(pods))
			}
			return &recoveryIssue{reason: ReasonRecoveryWaitingForPod, message: message}
		}
	}

	return nil
}

// Health and Raft reads can outlast a replacement. A second Ready Pod with
// the same name did not participate in those checks. Observe it on a new pass.
func (m *Manager) confirmRecoveryPods(ctx context.Context, cluster *api.OpenBaoCluster,
	restart *api.RestoreRestartStatus, observed []corev1.Pod,
) error {
	current, err := m.recoveryPods(ctx, cluster)
	if err != nil {
		return err
	}
	if err := checkRecoveryPods(current, restart); err != nil {
		return err
	}
	for i := range current {
		if current[i].UID != observed[i].UID {
			return &recoveryIssue{reason: ReasonRecoveryWaitingForPod,
				message: "Workload Pod " + current[i].Name + " changed during recovery checks. Waiting for a fresh observation."}
		}
	}
	return nil
}

// A session lasts one reconciliation. Reuse the authenticated connection,
// never a previously returned Raft configuration.
type recoverySession struct {
	active string
	client RecoveryClient
}

func (m *Manager) openRecoverySession(ctx context.Context, cluster *api.OpenBaoCluster) (*recoverySession, error) {
	active, err := m.targetHealth(ctx, cluster)
	if err != nil {
		return nil, &recoveryIssue{reason: ReasonRecoveryHealthUnavailable,
			message: "Cannot confirm every voter is initialized, unsealed, and healthy; inspect voter health and TLS trust", cause: err}
	}

	if m.recoveryClientFor == nil {
		return nil, recoveryBlocked("authenticated restore recovery client is required")
	}

	// A standby can still serve pre-restore auth or membership data.
	bao, err := m.recoveryClientFor(ctx, cluster, active.podName)
	if err != nil {
		return nil, &recoveryIssue{reason: ReasonRecoveryAccessUnavailable,
			message: "Cannot authenticate to active voter " + active.podName + "; repair restored operator JWT and TLS trust", cause: err}
	}
	return &recoverySession{active: active.podName, client: bao}, nil
}

func (s *recoverySession) checkMembership(ctx context.Context, cluster *api.OpenBaoCluster, pods []corev1.Pod) error {
	membership, err := s.client.ReadRaftConfiguration(ctx)
	if err != nil {
		return &recoveryIssue{reason: ReasonRecoveryAccessUnavailable,
			message: "Cannot read Raft membership through active voter " + s.active + "; check operator authentication, permissions, and connectivity", cause: err}
	}
	leader, err := recoveryLeader(cluster, pods, membership)
	if err != nil {
		return &recoveryIssue{reason: ReasonRecoveryMembershipChanged, message: err.Error() + "; inspect Raft membership before continuing"}
	}
	if leader != s.active {
		return &recoveryIssue{reason: ReasonRecoveryHealthUnavailable,
			message: fmt.Sprintf("Health identified %s as active, but Raft reported %s as leader. Waiting to recheck voter health and operator access", s.active, leader)}
	}

	return nil
}

func (m *Manager) applyRecoveryWorkload(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster, handoff bool) (string, error) {
	if !handoff || request.Status.Restart == nil {
		return "", nil
	}
	restart := request.Status.Restart
	if m.applyRetainedHandoff == nil || len(restart.Pods) != 1 {
		return "", recoveryBlocked("retained target workload preparation is unavailable; use Abandon for administrator recovery")
	}
	return m.applyRetainedHandoff(ctx, cluster, restart.Pods[0].StatefulSetUID)
}

// RetainedTargetBlocked reports a failed handoff precondition from
// [ApplyRetainedTargetHandoff]. The message is shown in restore status.
func RetainedTargetBlocked(message string) error {
	return recoveryBlocked("%s; use Abandon for administrator recovery", message)
}

func (m *Manager) recordRecoveryRestart(ctx context.Context, request *api.OpenBaoRestore, pods []corev1.Pod) error {
	before := request.DeepCopy()
	request.Status.Restart = &api.RestoreRestartStatus{}
	for i := range pods {
		pod := &pods[i]
		request.Status.Restart.Pods = append(request.Status.Restart.Pods, api.RestoreRestartPod{
			Name: pod.Name, UID: pod.UID, StatefulSetUID: metav1.GetControllerOf(pod).UID,
		})
	}
	request.Status.Message = "Administrator Resume accepted; restarting voters and read replicas while the management hold remains"
	return m.patchStatus(ctx, request, before)
}
