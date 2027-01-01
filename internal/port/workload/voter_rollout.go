package workload

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// UpgradeCandidate belongs to one Lifecycle pass. Voters identifies a pending
// change even when storage or growth blocks it. Only a prepared change has
// a PublishVoters callback. Accepted attempts resume from their checkpoint.
type UpgradeCandidate struct {
	Voters, Readers                  *appsv1.StatefulSet
	ResolvedImage, ResolvedInitImage string
	// VoterTarget and ReaderTarget identify the exact templates to publish.
	// TransitionHash binds the snapshot reservation to the upgrade while
	// allowing changes to voter resources and placement.
	VoterTarget, ReaderTarget, TransitionHash string
	// Serving confirms the workload assessment found no pending upgrade.
	Serving bool
	// Publication can defer a write. Observe the pool again before advancing.
	// PublishVoters runs recheck after staging the config and before applying the template.
	PublishVoters     func(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, recheck func() error) (recon.Result, error)
	PublishReaders    func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)
	imagePolicyAllows func(*openbaov1alpha1.OpenBaoCluster) bool
}

// RecordImagePolicyApproval binds permission to continue to the accepted
// images and inputs of this pass. Warn permits a failed verification.
func (n *UpgradeCandidate) RecordImagePolicyApproval(c *openbaov1alpha1.OpenBaoCluster) {
	in := Transition(c)
	if in == nil {
		n.imagePolicyAllows = nil
		return
	}
	uid, generation, accepted := c.UID, c.Generation, *in
	p := c.Status.Upgrade
	id, from, to := p.ExecutionID, p.FromVersion, p.TargetVersion
	n.imagePolicyAllows = func(live *openbaov1alpha1.OpenBaoCluster) bool {
		in := Transition(live)
		progress := live.Status.Upgrade
		return live.UID == uid && live.Generation == generation && in != nil && *in == accepted &&
			progress.ExecutionID == id && progress.FromVersion == from && progress.TargetVersion == to
	}
}

// ImagePolicyAllowsPublication reports whether the live request still matches this pass's policy decision.
func (n *UpgradeCandidate) ImagePolicyAllowsPublication(c *openbaov1alpha1.OpenBaoCluster) bool {
	return n != nil && n.imagePolicyAllows != nil && n.imagePolicyAllows(c)
}

// CurrentRollingRequest checks that an accepted rollout still belongs to
// this live request and reservation before a workload change.
func CurrentRollingRequest(cluster, live *openbaov1alpha1.OpenBaoCluster) bool {
	return live.UID == cluster.UID && live.Generation == cluster.Generation &&
		live.DeletionTimestamp == nil && !live.Spec.Paused && live.Annotations[constants.AnnotationRestoreHold] == "" &&
		(live.Status.BreakGlass == nil || !live.Status.BreakGlass.Active) &&
		live.Status.CurrentVersion == cluster.Status.CurrentVersion &&
		RequireRollingUpdate(live) == nil && RequireRollingUpdate(cluster) == nil &&
		ServingVoterPool(&live.Status) == ServingVoterPool(&cluster.Status) &&
		SameOperation(cluster.Status.OperationLock, live.Status.OperationLock)
}

// ErrVoterRolloutWaiting defers the next disruption until the safety checks pass.
var ErrVoterRolloutWaiting = errors.New("waiting for Raft voter rollout safety")

// ErrVoterTemplateRolloutPending defers a new template until the current rollout finishes.
var ErrVoterTemplateRolloutPending = errors.New("current voter rollout must finish before changing its template")

// RequestedRestartAt returns the cluster request before any reader-first hold.
func RequestedRestartAt(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil || cluster.Spec.Runtime == nil {
		return ""
	}
	return strings.TrimSpace(cluster.Spec.Runtime.RestartAt)
}

// PublishedRestartAt returns the restart request that reached this pool.
func PublishedRestartAt(sts *appsv1.StatefulSet) string {
	if sts == nil {
		return ""
	}
	return strings.TrimSpace(sts.Spec.Template.Annotations[constants.AnnotationRestartAt])
}

// VoterReplicaCount returns the published voter count. A pending scale request
// must not reduce the safety checks for voters that still exist.
func VoterReplicaCount(sts *appsv1.StatefulSet) (int32, error) {
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 {
		return 0, fmt.Errorf("%w: StatefulSet voter count is unavailable", ErrVoterRolloutWaiting)
	}
	return *sts.Spec.Replicas, nil
}

// RollingInputs identifies the publication to finish before the next request.
// The cluster still provides live pause, hold, policy and ownership checks.
type RollingInputs struct {
	Version string
	openbaov1alpha1.RollingUpgradeInputs
}

// RollingInputsFor returns the accepted target during execution. Legacy
// checkpoints need the original request, and retries validate the new request.
func RollingInputsFor(c *openbaov1alpha1.OpenBaoCluster) RollingInputs {
	if p := c.Status.Upgrade; p != nil && p.ExecutionID != "" && p.Inputs != nil && p.CompletedAt == nil && !p.Failed() {
		return RollingInputs{p.TargetVersion, *p.Inputs}
	}
	return RollingInputs{c.Spec.Version, openbaov1alpha1.RollingUpgradeInputs{
		Image: c.Spec.Image, Replicas: c.Spec.Replicas, ReadReplicas: DesiredReaders(c.Spec.ReadReplicas),
	}}
}

// ServerImage returns the requested reference for the selected target.
func (target RollingInputs) ServerImage() string {
	return resourceidentity.ServerImage(target.Version, target.Image)
}

// RollingVoters selects the population for a new version or returns the
// count bound to the accepted attempt. A nil set means only the request
// and any accepted inputs are available.
func RollingVoters(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) int32 {
	if p := cluster.Status.Upgrade; p != nil && p.Inputs != nil {
		return p.Inputs.Replicas
	}
	if sts == nil || sts.Spec.Replicas == nil {
		return cluster.Spec.Replicas
	}
	return max(cluster.Spec.Replicas, *sts.Spec.Replicas)
}

// RecordedGeneration reads the request generation carried by the template.
// A retained template may refer to an earlier request.
func RecordedGeneration(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (int64, bool) {
	source, err := strconv.ParseInt(sts.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	return source, err == nil && source > 0 && source <= cluster.Generation
}

// VoterTemplateSource checks the owner, pool and image recorded at publication.
// The StatefulSet controller can still be observing the new template.
func VoterTemplateSource(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (int64, bool) {
	if !ownedPool(cluster, sts) || *sts.Spec.Replicas == 0 || sts.Name != StableVoterStatefulSetName(cluster) {
		return 0, false
	}
	image := sts.Annotations[constants.AnnotationResolvedMainImage]
	if image == "" || OpenBaoContainerImage(&sts.Spec.Template.Spec) != image {
		return 0, false
	}
	return RecordedGeneration(cluster, sts)
}

// RolloutManager reconciles the serving voters and advances one published template.
// Readiness can save or clear a Raft observation on the StatefulSet. RollVoters
// can also pin a Pod UID, request leader step-down or delete the selected Pod.
type RolloutManager interface {
	ReconcileVoterPublicationReadiness(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) error
	RollVoters(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, AuthorizeVoterRollout) (VoterRollout, error)
	CheckReaderConfig(context.Context, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) error
}

// AuthorizeVoterRollout rechecks the live operation even when all voters have
// converged. A nonempty stepDownLeader also requires permission to transfer leadership.
type AuthorizeVoterRollout func(stepDownLeader string) error

// VoterRestartReadiness records Raft progress and checks the probed leadership
// of the restart target. The caller owns step-down and deletion.
type VoterRestartReadiness interface {
	ReconcileVoterRestartReadiness(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, target string, isLeader bool) error
}

// Transition returns the authorization recorded before publishing either pool.
// Legacy execution IDs do not authorize an OnDelete publication.
func Transition(c *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.RollingUpgradeInputs {
	if p := c.Status.Upgrade; p != nil && p.Inputs != nil && p.Inputs.TransitionHash != "" {
		return p.Inputs
	}
	return nil
}

// PublishedVoterTarget recognizes the conditional publication on its original
// StatefulSet. An unchanged retry can keep the earlier attempt's template.
func PublishedVoterTarget(c *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, actual string) bool {
	in := Transition(c)
	return in != nil && sts != nil && sts.UID != "" && string(sts.UID) == in.VoterUID &&
		sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType && c.Status.Upgrade.ExecutionID != "" &&
		actual == in.VoterTarget && (in.VoterCorrection && actual == in.VoterSource || sts.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID)
}

// VoterRollout reports one inventory indexed by ordinal. Completed ordinals can be
// non-contiguous because a leader stays until all standbys have moved.
type VoterRollout struct {
	Pods          []corev1.Pod
	Completed     []int32
	StepDownError error
	Converged     bool
	SteppingDown  string
}
