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
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// UpgradeCandidate belongs to one pass. Voters identifies a pending change
// even while storage or growth blocks it. Only a prepared change has a
// Publish function. An accepted attempt resumes from its own checkpoint.
type UpgradeCandidate struct {
	BeforeVoters                                 func() error
	Voters                                       *appsv1.StatefulSet
	Readers                                      *appsv1.StatefulSet
	ResolvedImage, ResolvedInitImage, ReaderHash string
	PublishReaders                               func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)
	// Serving confirms the workload assessment found no pending upgrade.
	Serving        bool
	TargetHash     string
	TransitionHash string
	Publish        func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)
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

// ErrVoterRolloutWaiting means the current partition must remain in place.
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
	if p := c.Status.Upgrade; p != nil && p.ExecutionID != "" && p.Inputs != nil && p.CompletedAt == nil && p.Failure == nil {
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

// VoterPublication identifies the template observed by the StatefulSet controller.
// The partition, current revision and ready count can change during its rollout.
type VoterPublication struct {
	ClusterUID, StatefulSetUID            types.UID
	Generation                            int64
	Replicas                              int32
	Revision, Fingerprint, Image, Version string
}

// VoterRolloutGuard validates the workload publication and checks current Pod
// identities and authenticated Raft catch-up before and after each replacement.
type VoterRolloutGuard interface {
	// The restart check authorizes a step-down before the target is replaced.
	VoterRestartGuard
	// ObserveVoterUpgrade validates the snapshot without reading or changing the workload.
	ObserveVoterUpgrade(*openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) (VoterPublication, bool)
	// CheckVoterConfig verifies the live ConfigMap against the accepted template.
	CheckVoterConfig(context.Context, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) error
	// A nil target confirms all voters. Before releasing an upgrade target,
	// verify its identity and that it has relinquished leadership.
	CheckVoterRollout(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod, bool) error
	// CheckVoterRetry checks the original Pod selected from a validated retry
	// checkpoint. Only an unavailable target can precede a stale higher ordinal.
	CheckVoterRetry(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod) error
}

// VoterRestartGuard requires Raft to confirm the probed leadership of the
// restart target as well as the health of the remaining voters.
type VoterRestartGuard interface {
	CheckVoterRestart(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, target string, isLeader bool) error
}

// Transition returns the authorization recorded before publishing either pool.
// Legacy execution IDs do not authorize an OnDelete publication.
func Transition(c *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.RollingUpgradeInputs {
	if p := c.Status.Upgrade; p != nil && p.Inputs != nil && p.Inputs.TransitionHash != "" {
		return p.Inputs
	}
	return nil
}

// VoterRollout reports a single inventory. Completed ordinals can be
// non-contiguous because a leader stays until all standbys have moved.
type VoterRollout struct {
	Pods          []corev1.Pod
	Completed     []int32
	StepDownError error
	Converged     bool
	SteppingDown  string
}

// VoterRoller advances one observed publication under a live authorization.
type VoterRoller interface {
	RollVoters(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, func(string) error) (VoterRollout, error)
	CheckReaderConfig(context.Context, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) error
}
