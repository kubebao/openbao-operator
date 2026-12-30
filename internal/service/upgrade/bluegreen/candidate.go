package bluegreen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
)

func ownedPool(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, revision string) bool {
	return sts != nil && sts.UID != "" && sts.DeletionTimestamp == nil &&
		sts.Name == resourceidentity.VoterStatefulSetName(c, revision) &&
		sts.Name != resourceidentity.ReadReplicaStatefulSetName(c) &&
		sts.Spec.Template.Labels[constants.LabelOpenBaoRevision] == revision &&
		resourceownership.HasManagedControllerOwnerProof(sts, c, api.GroupVersion.WithKind("OpenBaoCluster"))
}

func (m *Manager) verifyBlue(ctx context.Context, c *api.OpenBaoCluster) error {
	bg := c.Status.BlueGreen
	blue, err := m.readExecutionStatefulSet(ctx, c, portworkload.StableVoterStatefulSetName(c))
	if err != nil {
		return fmt.Errorf("read Blue voters: %w", err)
	}
	if !ownedPool(c, blue, bg.BlueRevision) || blue.UID != bg.Commitment.BlueUID || *blue.Spec.Replicas != bg.BlueReplicas {
		return fmt.Errorf("current Blue voters no longer match the accepted upgrade")
	}
	return nil
}

func (m *Manager) observeCandidate(ctx context.Context, c *api.OpenBaoCluster) (string, error) {
	if err := m.verifyBlue(ctx, c); err != nil {
		return "", err
	}
	_, binding, err := m.greenVoters(ctx, c)
	return binding, err
}

// Recheck the surviving pool independently of Blue. Retirement can span
// multiple passes after the Blue StatefulSet has already disappeared.
func (m *Manager) greenVoters(ctx context.Context, c *api.OpenBaoCluster) ([]corev1.Pod, string, error) {
	bg := c.Status.BlueGreen
	if bg.Commitment == nil {
		pods, err := m.getPodsByRevision(ctx, c, bg.GreenRevision)
		return pods, "", err
	}
	green, pods, err := m.readPromotedVoters(ctx, c, bg.GreenRevision)
	if err != nil {
		return nil, "", err
	}
	binding, err := candidateBinding(c, green, pods)
	if err != nil {
		return nil, "", err
	}
	// A replacement Pod may be waiting for this configuration to mount.
	if err := m.checkGreenTemplate(ctx, c, green); err != nil || binding == "" {
		return nil, "", err
	}
	return pods, binding, nil
}

// Pin the first verified Green publication even while the StatefulSet
// converges. Only the deployed controller revision can enter the mesh.
func (m *Manager) observeDeployment(ctx context.Context, c *api.OpenBaoCluster, set *appsv1.StatefulSet) (phaseOutcome, bool, error) {
	bg := c.Status.BlueGreen
	commit := bg.Commitment
	if !matchesGreen(c, set) || commit.GreenUID != "" && commit.GreenUID != set.UID {
		return phaseOutcome{}, true, fmt.Errorf("unexpected Green StatefulSet during deployment")
	}
	if err := m.checkGreenTemplate(ctx, c, set); err != nil {
		return phaseOutcome{}, true, err
	}
	if commit.GreenUID == "" {
		fingerprint, err := portworkload.TemplateFingerprint(&set.Spec.Template)
		if err != nil {
			return phaseOutcome{}, true, fmt.Errorf("identify deployed Green template: %w", err)
		}
		commit.GreenUID, commit.GreenTemplateHash = set.UID, fingerprint
	}
	if !portworkload.CurrentReplicasReady(set) || set.Status.UpdateRevision == "" || set.Status.UpdateRevision != set.Status.CurrentRevision {
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}
	if commit.GreenControllerRevision == "" {
		commit.GreenControllerRevision = set.Status.UpdateRevision
	}
	binding, err := m.observeCandidate(ctx, c)
	if err != nil || binding == "" {
		return requeueAfterOutcome(constants.RequeueShort), true, err
	}
	return phaseOutcome{}, false, nil
}

// A Ready Pod can outlive its ConfigMap. Check both the template and its
// mounted bytes before accepting a deployment or using the candidate.
func (m *Manager) checkGreenTemplate(ctx context.Context, c *api.OpenBaoCluster, set *appsv1.StatefulSet) error {
	if m.workloadRuntime == nil {
		return fmt.Errorf("workload runtime is not configured")
	}
	bg := c.Status.BlueGreen
	initImage := portworkload.ConfigInitContainerImage(&set.Spec.Template.Spec)
	if initImage == "" {
		return fmt.Errorf("the Green workload has no configuration init image")
	}
	pinned := c.DeepCopy()
	pinned.Spec.Version, pinned.Spec.Image, pinned.Spec.Replicas = bg.GreenVersion, bg.GreenImage, bg.GreenReplicas
	pinned.Spec.InitContainer = &api.InitContainerConfig{Enabled: true, Image: initImage}
	if bg.Commitment.GreenUID == "" && bg.Commitment.GreenTemplateHash == "" {
		target, err := renderGreen(pinned, bg.GreenRevision, bg.GreenImage, initImage)
		if err != nil {
			return err
		}
		if target.hash != bg.Commitment.TargetHash {
			return fmt.Errorf("the Green workload does not match the accepted target")
		}
		return m.workloadRuntime.CheckGreenTemplate(ctx, pinned, set, target.config, target.image, target.init)
	}
	if err := checkGreenPublication(bg.Commitment, set); err != nil {
		return err
	}
	// A later proposal can only supply repair bytes. The workload manager
	// checks their hash against the installed template before restoring a key.
	content, err := configuration.Render(pinned, greenRenderOptions(pinned, bg.BlueRevision))
	if err != nil {
		content = ""
	}
	return m.workloadRuntime.CheckGreenTemplate(ctx, pinned, set, content, bg.GreenImage, initImage)
}

func checkGreenPublication(commit *api.BlueGreenCommitment, set *appsv1.StatefulSet) error {
	fingerprint, err := portworkload.TemplateFingerprint(&set.Spec.Template)
	if err != nil {
		return fmt.Errorf("identify deployed Green template: %w", err)
	}
	if commit.GreenUID == "" || commit.GreenUID != set.UID || commit.GreenTemplateHash != fingerprint {
		return fmt.Errorf("the installed Green template changed")
	}
	return nil
}

func matchesGreen(c *api.OpenBaoCluster, set *appsv1.StatefulSet) bool {
	bg := c.Status.BlueGreen
	return ownedPool(c, set, bg.GreenRevision) && set.Spec.Replicas != nil && *set.Spec.Replicas == bg.GreenReplicas &&
		portworkload.OpenBaoContainerImage(&set.Spec.Template.Spec) == bg.GreenImage
}

// Bind synchronization to the deployed workload and its Pod identities.
// Strengthening validation for the same Pods does not replace the workload.
func candidateBinding(c *api.OpenBaoCluster, set *appsv1.StatefulSet, pods []corev1.Pod) (string, error) {
	bg := c.Status.BlueGreen
	commit := bg.Commitment
	if !matchesGreen(c, set) || set.UID != commit.GreenUID {
		return "", fmt.Errorf("deployed Green workload no longer matches the accepted upgrade")
	}
	revision := set.Status.UpdateRevision
	if revision == "" || revision != set.Status.CurrentRevision || !portworkload.CurrentReplicasReady(set) ||
		len(pods) != int(bg.GreenReplicas) {
		return "", nil
	}
	if revision != commit.GreenControllerRevision {
		return "", fmt.Errorf("the Green controller revision changed after admission")
	}
	ids, ok := readyCandidatePods(set, pods)
	if !ok {
		return "", nil
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%q", append(ids, string(c.UID), bg.OperationID,
		string(commit.BlueUID), string(set.UID), bg.GreenRevision, revision, commit.TargetHash, commit.GreenTemplateHash)))
	return hex.EncodeToString(digest[:]), nil
}

func readyCandidatePods(set *appsv1.StatefulSet, pods []corev1.Pod) ([]string, bool) {
	names := make(map[string]bool, len(pods))
	seen := make(map[types.UID]bool, len(pods))
	ids := make([]string, 0, len(pods))
	for i := range pods {
		pod := &pods[i]
		sealed, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
		if err != nil || !present || sealed || pod.UID == "" || seen[pod.UID] || names[pod.Name] ||
			pod.Status.Phase != corev1.PodRunning || !resourceownership.IsStatefulSetPod(pod, set) ||
			!portworkload.ReadyWithPublishedConfig(set, pod) {
			return nil, false
		}
		seen[pod.UID], names[pod.Name] = true, true
		ids = append(ids, pod.Name+"="+string(pod.UID))
	}
	slices.Sort(ids)
	return ids, true
}

func (m *Manager) checkSyncCandidate(ctx context.Context, c *api.OpenBaoCluster) error {
	binding, err := m.observeCandidate(ctx, c)
	if err != nil {
		return err
	}
	if binding == "" || binding != c.Status.BlueGreen.Commitment.SyncBinding {
		return fmt.Errorf("the Green candidate changed since synchronization started")
	}
	return nil
}

func (m *Manager) verifyPromotion(ctx context.Context, c *api.OpenBaoCluster) error {
	bg := c.Status.BlueGreen
	if err := checkAcceptedPromotion(bg); err != nil {
		return err
	}
	commit := bg.Commitment
	duration, hook, err := effectiveRequirements(c)
	if err != nil {
		return err
	}
	if duration != commit.MinSyncDuration || hook != commit.HookSpecHash || requiresApproval(c) && !bg.ManualPromotionRequired {
		return fmt.Errorf("the Green promotion requirements changed since acceptance")
	}
	return m.checkSyncCandidate(ctx, c)
}
