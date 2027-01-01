package workload

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RollingTarget returns the exact template identity used by the publication guard.
func (m *Manager) RollingTarget(ctx context.Context, logger logr.Logger, c *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, spec StatefulSetSpec, content string) (string, error) {
	desired, err := m.rollingPool(ctx, logger, c, existing, spec, content)
	if err != nil {
		return "", err
	}
	return renderedTarget(existing, desired)
}

func (m *Manager) rollingPool(ctx context.Context, logger logr.Logger, c *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, spec StatefulSetSpec, content string) (*appsv1.StatefulSet, error) {
	key, err := m.resolveStaticUnsealSource(ctx, logger, c, existing, spec)
	if err != nil {
		return nil, err
	}
	spec.staticUnsealSecret = key
	return m.renderPool(c, content, spec, existing)
}

// AssessTransition renders once. Only the snapshot comparison can ignore
// voter placement and resources. The publication check covers every field.
func (m *Manager) AssessTransition(ctx context.Context, logger logr.Logger, c *openbaov1alpha1.OpenBaoCluster, next *portworkload.UpgradeCandidate, spec StatefulSetSpec, content string) error {
	desired, err := m.rollingPool(ctx, logger, c, next.Voters, spec, content)
	if err != nil {
		return err
	}
	next.ResolvedImage = portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)
	next.ResolvedInitImage = portworkload.ConfigInitContainerImage(&desired.Spec.Template.Spec)
	next.TargetHash, err = renderedTarget(next.Voters, desired)
	if err != nil {
		return err
	}
	transition, err := transitionTarget(next.Voters, desired)
	if err != nil {
		return err
	}
	next.TransitionHash = rolloutDigest(struct {
		Cluster, Serving, From, Version, Image, Template string
		Readers                                          *openbaov1alpha1.ReadReplicaConfig
		ServerPolicy, HelperPolicy                       *openbaov1alpha1.ImageVerificationConfig
	}{string(c.UID), string(next.Voters.UID), c.Status.CurrentVersion, c.Spec.Version, c.Spec.Image, transition,
		c.Spec.ReadReplicas, c.Spec.ImageVerification, c.Spec.OperatorImageVerification})
	return nil
}

func transitionTarget(existing, desired *appsv1.StatefulSet) (string, error) {
	normalized := desired.DeepCopy()
	pod := &normalized.Spec.Template.Spec
	pod.NodeSelector, pod.Tolerations, pod.Affinity, pod.TopologySpreadConstraints = nil, nil, nil, nil
	for i := range pod.Containers {
		if pod.Containers[i].Name == constants.ContainerBao {
			pod.Containers[i].Resources.Requests = nil
			pod.Containers[i].Resources.Limits = nil
		}
	}
	return renderedTarget(existing, normalized)
}

// Resolve defaults for the approval without changing the rollout marker.
// Older markers identify the original render before Kubernetes defaulting.
func renderedTarget(existing, desired *appsv1.StatefulSet) (string, error) {
	next := *desired
	desired.Spec.Template.Spec.DeepCopyInto(&next.Spec.Template.Spec)
	portworkload.SetImagePullPolicies(existing, &next.Spec.Template.Spec)
	return portworkload.RollingTarget(&next)
}

func (spec StatefulSetSpec) checkRollingTarget(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) error {
	if spec.RollingTarget == "" {
		return nil
	}
	observed, err := renderedTarget(existing, desired)
	if err != nil {
		return err
	}
	if observed != spec.RollingTarget || !spec.approvedTarget(cluster, existing) {
		return fmt.Errorf("rolling preparation changed: %w", portworkload.ErrVoterRolloutWaiting)
	}
	return nil
}

// VoterRolloutOwnsReplacements reports whether a separate restart must yield.
// Even an incomplete publication can block a restart while revisions differ.
func VoterRolloutOwnsReplacements(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	template := readVoterTemplate(sts)
	if template.hasReplacementHold(cluster) {
		return true
	}
	return portworkload.HasDistinctVoterRevisions(sts) &&
		!template.retainsCurrentRevision(cluster)
}

// A repair or retry can still own the voters after the revisions converge.
func (v voterTemplate) hasReplacementHold(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return v.repair != "" || v.heldForRetry(cluster) || v.sts.Annotations[constants.AnnotationVoterReplacement] != "" || v.sts.Annotations[constants.AnnotationVoterRolloutPending] != ""
}

// OnDelete without a repair belongs to the failed upgrade. Without an upgrade
// it is left over from a restore, and Workload returns it to RollingUpdate.
func (v voterTemplate) heldForRetry(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return v.repair == "" && cluster.Status.Upgrade != nil && portworkload.Transition(cluster) == nil &&
		v.sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType
}

// workloadOwnsRollout selects ordinary rollouts and repairs. AdminOps keeps
// a published version change even after a later edit changes the generation.
func (v voterTemplate) workloadOwnsRollout(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if v.marker == "" {
		return false
	}
	// A full partition can be the only write that committed before a
	// publication conflict. There is no older rollout left to finish.
	if !v.hasDistinctRevisions() && !v.hasReplacementHold(cluster) && !v.currentGeneration(cluster) {
		return false
	}
	return !v.publishedUpgrade(cluster) && !v.changesVersion(cluster)
}

// ReconcileVoterRollout advances ordinary template replacements after init and
// unseal reconciliation. Upgrades use the same replacement checks under their own lock.
func (m *Manager) ReconcileVoterRollout(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	if skipVoterRollout(cluster) {
		return recon.Result{}, nil
	}
	sts := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return recon.Result{}, nil
		}
		return recon.Result{}, err
	}
	if sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.rollOrdinary(ctx, logger, cluster, sts)
}

func skipVoterRollout(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Spec.Paused || cluster.DeletionTimestamp != nil ||
		(cluster.Status.BreakGlass != nil && cluster.Status.BreakGlass.Active && cluster.Spec.BreakGlassAck != cluster.Status.BreakGlass.Nonce) ||
		!cluster.Status.Initialized || cluster.Status.Upgrade != nil ||
		!portworkload.ServingPoolKnown(cluster)
}

func (m *Manager) voterRolloutHeld(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.Pod, err error) (recon.Result, error) {
	if !errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{}, err
	}
	target := "voter pool"
	if pod != nil {
		target = pod.Name
	}
	logger.Info("Holding voter template rollout", "target", target, "reason", err.Error())
	if m.recorder != nil {
		m.recorder.Eventf(cluster, nil, corev1.EventTypeNormal, constants.ReasonVoterRolloutWaiting,
			"ReconcileVoterRollout", "Holding replacement of %s: %s", target, err.Error())
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
