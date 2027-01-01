package workload

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// prepareVoterTemplateRollout protects the published voters before the caller
// writes the ConfigMap and StatefulSet. Hash the rendered template before API
// defaulting to detect field removals as well as additions.
func (m *Manager) prepareVoterTemplateRollout(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec,
	existing, desired *appsv1.StatefulSet,
) error {
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		existing.Spec.Replicas == nil || *existing.Spec.Replicas < 1 {
		return nil
	}
	if !portworkload.ServingPoolKnown(cluster) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	template := readVoterTemplate(existing)
	if err := m.guardPoolsOnWithdrawal(ctx, cluster, template, desired); err != nil {
		return err
	}
	return m.prepareRollingTemplate(ctx, cluster, template, desired)
}

func (m *Manager) prepareRollingTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet,
) error {
	fingerprint, err := portworkload.TemplateFingerprint(&desired.Spec.Template)
	if err != nil {
		return err
	}
	if handled, err := prepareSingleVoter(cluster, template, desired); handled || err != nil {
		return err
	}
	return m.prepareVoterPublication(ctx, cluster, template, desired, fingerprint)
}

// A single voter can adopt an ordinary change directly. A version
// change or interrupted expansion still needs its partition.
func prepareSingleVoter(
	cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired *appsv1.StatefulSet,
) (bool, error) {
	existing := template.sts
	if *existing.Spec.Replicas != 1 || template.holdsUpgradeGrowth(cluster) {
		return false, nil
	}
	if progress := cluster.Status.Upgrade; progress != nil {
		// A legacy or failed attempt might lack accepted inputs.
		// Never publish the next version through an open partition.
		if progress.TargetVersion != "" && progress.TargetVersion != portworkload.RollingInputsFor(cluster).Version {
			return true, portworkload.ErrVoterTemplateRolloutPending
		}
		return true, nil
	}
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas > 1 {
		return !pendingVersionUpgrade(cluster) && portworkload.VoterPartition(existing) == 0, nil
	}
	return true, nil
}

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
	if observed != spec.RollingTarget || !approvedRollingTarget(cluster, existing, observed) {
		return fmt.Errorf("rolling preparation changed: %w", portworkload.ErrVoterRolloutWaiting)
	}
	return nil
}

func (m *Manager) prepareVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string,
) error {
	existing := template.sts
	action := template.planPublication(cluster, desired, fingerprint)
	if action == rebindVoterRepair {
		if err := m.holdVoterTemplate(ctx, cluster, existing, fingerprint); err != nil {
			return err
		}
		// Use the patched object for both the scale decision and any
		// subsequent write.
		template = readVoterTemplate(existing)
		action = template.planPublication(cluster, desired, fingerprint)
	}

	marker, err := m.applyVoterHold(ctx, cluster, template, desired, fingerprint, action)
	if err == nil {
		desired.Annotations[constants.AnnotationVoterRolloutTemplate] = marker
	}
	return err
}

// A replacement needs fresh evidence that all voters still use the original
// revision. Both paths must lock the partition before publishing the template.
func (m *Manager) freezeVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, refresh bool,
) error {
	if refresh {
		err := m.checkPoolPods(ctx, existing, func(_ int32, pod *corev1.Pod) bool {
			image, _ := observedPodImage(existing, pod, cluster.Status.CurrentVersion)
			return image != "" && portworkload.PodReady(pod) && pod.Labels[appsv1.StatefulSetRevisionLabel] == existing.Status.CurrentRevision
		})
		if err != nil {
			return err
		}
		var live openbaov1alpha1.OpenBaoCluster
		if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), &live); err != nil {
			return fmt.Errorf("confirm replacement of frozen voter template: %w", err)
		}
		if !portworkload.CurrentRollingRequest(cluster, &live) || live.Status.Upgrade != nil ||
			!ptr.Equal(cluster.Status.RollingPreparation(), live.Status.RollingPreparation()) {
			return portworkload.ErrVoterTemplateRolloutPending
		}
	}
	return m.lockVoterPartition(ctx, cluster, existing, frozenVoterPartition(cluster, existing))
}

func (m *Manager) applyVoterHold(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string, action voterPublicationAction,
) (string, error) {
	existing := template.sts
	switch action {
	case waitForVoterRollout:
		return "", portworkload.ErrVoterTemplateRolloutPending
	case keepVoterTemplate:
		return template.marker, nil
	case keepVoterPartition:
		return fingerprint, m.lockVoterPartition(ctx, cluster, existing, portworkload.VoterPartition(existing))
	case holdVoterRetry:
		return fingerprint, m.holdVoterTemplate(ctx, cluster, existing, "")
	case freezeVoterPartition, refreshVoterPreparation:
		return fingerprint, m.freezeVoterPublication(ctx, cluster, existing, action == refreshVoterPreparation)
	case restoreVoterMarkers:
		return "", m.restoreFrozenVoterPublication(ctx, cluster, template, desired, fingerprint)
	case withdrawVoterUpgrade:
		return fingerprint, nil
	case repairVoterTemplate:
		if err := m.requireVoterTemplateRepair(ctx, template); err != nil {
			return "", err
		}
		return fingerprint, m.holdVoterTemplate(ctx, cluster, existing, fingerprint)
	default:
		return "", fmt.Errorf("unknown voter publication action %d", action)
	}
}

// Older operators could freeze a version upgrade without a fingerprint. Only
// restore its markers before the first replacement, when API defaulting and
// admission produce the exact template that is already on the StatefulSet.
func (m *Manager) restoreFrozenVoterPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
	desired *appsv1.StatefulSet, fingerprint string,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	existing := template.sts
	_, observed := template.observedSourceGeneration(cluster)
	if !observed || template.repair != "" || !template.frozenAtCurrentRevision() ||
		(template.version != "" && template.version != cluster.Spec.Version) || image != template.image ||
		!ptr.Equal(desired.Spec.Replicas, existing.Spec.Replicas) ||
		portworkload.RollingVoters(cluster, existing) != *existing.Spec.Replicas {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	candidate, err := m.previewTemplate(ctx, cluster, existing, desired)
	if err != nil {
		return err
	}
	if !apiequality.Semantic.DeepEqual(*candidate, existing.Spec.Template) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	// Only restore markers on the exact publication that passed the preview.
	marked := existing.DeepCopy()
	marked.Annotations[constants.AnnotationVoterRolloutTemplate] = fingerprint
	marked.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	if err := resourceapply.PatchVoterRollout(ctx, m.client, existing, marked); err != nil {
		return fmt.Errorf("restore frozen voter publication markers: %w", err)
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

func (m *Manager) previewTemplate(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet,
) (*corev1.PodTemplateSpec, error) {
	response, err := m.applyStatefulSet(ctx, client.NewDryRunClient(m.client), cluster, existing, desired.DeepCopy())
	if err != nil {
		return nil, fmt.Errorf("preview StatefulSet %s: %w", existing.Name, err)
	}
	if response.UID != existing.UID {
		return nil, fmt.Errorf("StatefulSet %s changed during publication preview", existing.Name)
	}
	return &response.Spec.Template, nil
}

// A hold can precede a failed publication. Recheck even a no-op so a
// concurrent release cannot authorize publication against a stale partition.
func (m *Manager) updateVoterHold(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet,
	prepare func(*appsv1.StatefulSet) *appsv1.StatefulSet,
) error {
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(existing), live); err != nil {
		return fmt.Errorf("confirm voter workload before holding the template: %w", err)
	}
	if live.UID != existing.UID || live.ResourceVersion != existing.ResourceVersion || live.DeletionTimestamp != nil {
		return apierrors.NewConflict(appsv1.Resource("statefulsets"), live.Name, fmt.Errorf("StatefulSet changed before holding the voter template"))
	}
	if err := resourceownership.RequireOwnerProof("hold voter template", live, cluster); err != nil {
		return err
	}
	held := prepare(live)
	delete(held.Annotations, constants.AnnotationVoterRolloutObservation)
	if apiequality.Semantic.DeepEqual(live.Spec.UpdateStrategy, held.Spec.UpdateStrategy) && apiequality.Semantic.DeepEqual(live.Annotations, held.Annotations) {
		return nil
	}
	if err := resourceapply.PatchVoterRollout(ctx, m.client, live, held); err != nil {
		return fmt.Errorf("hold voter template before publication: %w", err)
	}
	*existing = *held.DeepCopy()
	return nil
}

func (m *Manager) lockVoterPartition(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, partition int32,
) error {
	return m.updateVoterHold(ctx, cluster, existing, func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		return portworkload.WithPartition(live, partition)
	})
}

// The read pool can finish restarting or start draining while the upgrade is
// frozen. Keep the published voter restart and fingerprint all other changes.
func (spec StatefulSetSpec) preserveFrozenRestart(cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet) {
	if spec.RestartAt == nil || spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || !cluster.Status.Initialized ||
		!portworkload.ServingPoolKnown(cluster) || existing.Spec.Replicas == nil || (*existing.Spec.Replicas <= 1 && cluster.Spec.Replicas <= 1) {
		return
	}
	v := readVoterTemplate(existing)
	published := v.publishedUpgrade(cluster) && v.frozenAtCurrentRevision()
	if !published && !v.needsFrozenRefresh(cluster) {
		return
	}
	if restartAt, ok := v.sts.Spec.Template.Annotations[constants.AnnotationRestartAt]; ok {
		desired.Spec.Template.Annotations[constants.AnnotationRestartAt] = restartAt
	} else {
		delete(desired.Spec.Template.Annotations, constants.AnnotationRestartAt)
	}
}

func (v voterTemplate) scaleAllowed(cluster *openbaov1alpha1.OpenBaoCluster, desired *appsv1.StatefulSet) bool {
	current := *v.sts.Spec.Replicas
	if cluster.Spec.Replicas == current {
		return true
	}
	// A completed retry can restore RollingUpdate before the controller
	// acknowledges the request. Preserve the selected count through both.
	p := cluster.Status.Upgrade
	if ptr.Equal(desired.Spec.Replicas, v.sts.Spec.Replicas) &&
		(p != nil && p.Failure != nil && v.repair == "" || v.publishedUpgrade(cluster) || v.needsFrozenRefresh(cluster)) {
		return true
	}
	if v.repair != "" {
		return false
	}
	if v.sts.Status.CurrentRevision == v.sts.Status.UpdateRevision {
		return true
	}
	// Publication can commit before the replica patch conflicts. Resume
	// growth only while the same upgrade still holds every target ordinal.
	return desired.Spec.Replicas != nil && *desired.Spec.Replicas == cluster.Spec.Replicas &&
		v.holdsUpgradeGrowth(cluster) && v.currentGeneration(cluster) && v.frozenAtCurrentRevision()
}

// Stage a corrected template without raising an in-flight partition or allowing
// Kubernetes to advance on readiness alone. Guarded repairs own replacements
// until every voter has the requested template and fresh Raft health. Only an
// ordinary repair records its template. An upgrade retry has no such record.
func (m *Manager) holdVoterTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, repair string) error {
	return m.updateVoterHold(ctx, cluster, existing, func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		held := live.DeepCopy()
		held.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		if repair != "" {
			metav1.SetMetaDataAnnotation(&held.ObjectMeta, constants.AnnotationVoterTemplateRepair, repair)
		}
		return held
	})
}

// VoterRolloutOwnsReplacements reports whether a separate restart must yield.
// Even an incomplete publication can block a restart while revisions differ.
func VoterRolloutOwnsReplacements(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	template := readVoterTemplate(sts)
	if template.hasReplacementHold(cluster) {
		return true
	}
	return sts.Status.CurrentRevision != sts.Status.UpdateRevision &&
		!template.retainsCurrentRevision(cluster)
}

// A repair or retry can still own the voters after the revisions converge.
func (v voterTemplate) hasReplacementHold(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return v.repair != "" || v.heldForRetry(cluster)
}

// OnDelete without a repair belongs to the failed upgrade. Without an upgrade
// it is left over from a restore, and Workload returns it to RollingUpdate.
func (v voterTemplate) heldForRetry(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return v.repair == "" && cluster.Status.Upgrade != nil &&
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

// An interrupted scale-up or a withdrawn upgrade can leave the only voter
// locked. Release it once the template matches the current request.
func (m *Manager) reconcileSingleVoterPartition(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
) (recon.Result, error) {
	if template.singleVoterHeld(cluster) {
		return recon.Result{}, nil
	}
	sts := template.sts
	if err := resourceownership.RequireOwnerProof("resume single voter rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if !observedVoterRevision(sts) {
		return wait, nil
	}
	pod, err := m.poolPod(ctx, sts.Namespace, sts.Name+"-0")
	if err != nil {
		return wait, err
	}
	// OrderedReady can wait for an unready Pod after the release.
	if pod == nil || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) {
		return wait, nil
	}
	if err := m.checkActivation(ctx, logger, cluster, sts, pod); err != nil {
		return m.voterRolloutHeld(logger, cluster, pod, err)
	}
	return m.advanceVoterPartition(ctx, logger, sts, 0)
}

// A pending version change or an active operation owns the partition.
// Ordinary activation can proceed only on a publication for this request.
func (v voterTemplate) singleVoterHeld(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return portworkload.VoterPartition(v.sts) <= 0 ||
		cluster.Spec.Replicas != 1 || !portworkload.ServesRequestedVersion(cluster) || v.changesVersion(cluster) ||
		cluster.Status.OperationLock != nil || v.sts.DeletionTimestamp != nil ||
		v.hasReplacementHold(cluster) || !v.currentGeneration(cluster)
}

// ReconcileVoterRollout advances ordinary template replacements after init and
// unseal reconciliation. Managed version upgrades retain their own partition owner.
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
	return m.reconcilePublishedVoterRollout(ctx, logger, cluster, sts)
}

func (m *Manager) reconcilePublishedVoterRollout(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	template := readVoterTemplate(sts)
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 1 {
		return m.reconcileSingleVoterPartition(ctx, logger, cluster, template)
	}
	if !template.workloadOwnsRollout(cluster) {
		return recon.Result{}, nil
	}
	if err := resourceownership.RequireOwnerProof("advance voter template rollout", sts, cluster); err != nil {
		return recon.Result{}, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0 {
		return recon.Result{}, nil
	}
	if !observedVoterRevision(sts) || template.awaitingRepairTemplate() {
		return wait, nil
	}
	if template.repair == "" && portworkload.VoterPartition(sts) == 0 {
		return recon.Result{}, nil
	}

	return m.activatePublishedVoter(ctx, logger, cluster, template)
}

func (m *Manager) activatePublishedVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate,
) (recon.Result, error) {
	sts := template.sts
	step, err := resourceapply.NextVoter(ctx, m.reader, sts, portworkload.VoterActivation{})
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if err != nil {
		return recon.Result{}, err
	}
	if step.Action == portworkload.WaitForVoter {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if step.Action == portworkload.VerifyVoters && template.repair != "" {
		return m.finishVoterTemplateRepair(ctx, logger, cluster, sts)
	}
	target := step.Pod
	if err := m.checkActivation(ctx, logger, cluster, sts, target); err != nil {
		return m.voterRolloutHeld(logger, cluster, target, err)
	}
	if step.Action == portworkload.RepairVoter && template.repair != "" {
		if err := resourceapply.DeleteVoter(ctx, m.reader, m.client, sts, target); err != nil {
			return m.voterRolloutHeld(logger, cluster, target, err)
		}
		logger.Info("Replacing voter for corrected template", "pod", target.Name, "uid", target.UID)
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	return m.advanceVoterPartition(ctx, logger, sts, step.Ordinal)
}

// Check health using the published voter count. Recheck authority using
// the original request, which can include a pending capacity change.
func (m *Manager) checkActivation(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) error {
	action := voterDisruption{}
	if target != nil {
		action = voterDisruption{target: target.Name, targetUID: string(target.UID), replacing: true}
	}
	if err := m.checkVoterDisruption(ctx, logger, cluster, sts, action); err != nil {
		return err
	}
	if sts.Spec.Template.Annotations[configHashAnnotation] != "" {
		if err := m.CheckVoterConfig(ctx, cluster, sts); err != nil {
			return err
		}
	}
	return m.checkTopology(ctx, cluster)
}

func (m *Manager) advanceVoterPartition(ctx context.Context, logger logr.Logger, sts *appsv1.StatefulSet, ordinal int32) (recon.Result, error) {
	if err := resourceapply.ReleaseVoter(ctx, m.client, sts, ordinal); err != nil {
		return recon.Result{}, fmt.Errorf("advance voter template partition: %w", err)
	}
	logger.Info("Advanced voter template rollout", "statefulset", sts.Name, "partition", ordinal)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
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
