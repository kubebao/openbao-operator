package workload

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Deleting a StatefulSet retains its data. Recreation must neither initialize
// a second installation nor bypass a pending upgrade or Raft removal.
func (m *Manager) checkPoolRecreation(ctx context.Context, cluster *api.OpenBaoCluster, name string, spec StatefulSetSpec, content string) error {
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, name)
	if err != nil {
		return err
	}
	if len(claims) == 0 {
		if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter && !spec.DisableSelfInit && portworkload.InstallationStarted(&cluster.Status) {
			return fmt.Errorf("%w: missing data claims for the existing voter pool %s. Recover the original volumes before restarting voters", ErrStatefulSetPrerequisitesMissing, name)
		}
		return nil
	}
	proof := installedPool(cluster, spec.Pool)
	if !settledPool(cluster) || !canRecover(proof) ||
		proof.RecoveryID != spec.PoolRecoveryID(cluster, content, m.platform, claims) {
		return fmt.Errorf("%w: cannot recreate StatefulSet %s over retained data. Verify the installed images, original claims and accepted request before recovery", ErrStatefulSetPrerequisitesMissing, name)
	}
	// A Pod can outlive the controller that published it. Never let a new
	// StatefulSet adopt an orphan or compete for a mounted volume.
	for i := range spec.Replicas {
		pod, err := m.poolPod(ctx, cluster.Namespace, fmt.Sprintf("%s-%d", name, i))
		if err != nil {
			return fmt.Errorf("check retained Pod for %s: %w", name, err)
		}
		if pod != nil {
			return fmt.Errorf("%w: waiting for Pod %s to terminate before recreating StatefulSet %s", ErrStatefulSetPrerequisitesMissing, pod.Name, name)
		}
	}
	return m.confirmRecreation(ctx, cluster, spec.Pool, *proof)
}

func (m *Manager) confirmRecreation(ctx context.Context, cluster *api.OpenBaoCluster, pool string, proof api.InstalledPool) error {
	if m.readTopology == nil {
		return nil
	}
	live, err := m.readTopology(ctx, cluster)
	if err != nil {
		return err
	}
	current := installedPool(live, pool)
	if !settledPool(live) || current == nil || *current != proof {
		return fmt.Errorf("%w: the recovery checkpoint for pool %s changed before recreation", ErrStatefulSetPrerequisitesMissing, pool)
	}
	return nil
}

func canRecover(proof *api.InstalledPool) bool {
	return proof != nil && proof.StatefulSetUID != "" && proof.Generation > 0 && proof.RecoveryID != ""
}

// The StatefulSet deletes data claims on scale-down. A surviving claim
// for a new ordinal can belong to a removed peer, even with our cluster UID.
func (m *Manager) checkNewOrdinals(ctx context.Context, cluster *api.OpenBaoCluster, pool string, current, target int32) error {
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, pool)
	if err != nil {
		return err
	}
	for i := range claims {
		ordinal, match := resourceidentity.DataClaimOrdinal(pool, claims[i].Name)
		if match && ordinal >= int64(current) && ordinal < int64(target) {
			return fmt.Errorf("%w: cannot grow StatefulSet %s while retained data claim %s occupies a new ordinal", ErrStatefulSetPrerequisitesMissing, pool, claims[i].Name)
		}
	}
	return nil
}

func settledPool(cluster *api.OpenBaoCluster) bool {
	s := &cluster.Status
	return s.Initialized && s.Upgrade == nil && s.OperationLock == nil &&
		s.CurrentVersion != "" && s.CurrentVersion == cluster.Spec.Version &&
		(s.BlueGreen == nil || s.BlueGreen.Phase == api.PhaseIdle)
}

func installedPool(c *api.OpenBaoCluster, pool string) *api.InstalledPool {
	s := c.Status.Installation()
	if s == nil {
		return nil
	}
	if pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return s.Readers
	}
	return s.Voters
}

// PoolRecoveryID binds a resolved runtime to the exact data claims in ordinal
// order. Empty means the evidence is incomplete. An image tag identifies a
// reference only. The normal image policy must still allow the new publication.
func (spec StatefulSetSpec) PoolRecoveryID(c *api.OpenBaoCluster, content, platform string, claims []metav1.PartialObjectMetadata) string {
	return spec.poolRecoveryID(c, content, platform, claims, nil)
}

func (spec StatefulSetSpec) poolRecoveryID(c *api.OpenBaoCluster, content, platform string, claims []metav1.PartialObjectMetadata, installed *appsv1.StatefulSet) string {
	if c.UID == "" || spec.Replicas <= 0 || int64(len(claims)) != int64(spec.Replicas) {
		return ""
	}
	// Hash the operator rendering before API defaults, projection keys and
	// one-time handoff markers. The same template can survive an unrelated
	// request edit. A new helper default or different HCL cannot.
	desired, err := buildStatefulSetForSpec(c, content, true, spec, platform)
	if err != nil {
		return ""
	}
	fingerprint, err := voterTemplateFingerprint(&desired.Spec.Template)
	if err != nil || (installed != nil && !matchesInstalledTemplate(c, spec, desired, installed)) {
		return ""
	}
	name := desired.Name
	ids := retainedClaimIDs(c, name, claims)
	if ids == nil {
		return ""
	}
	identity := fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s", c.UID, name, c.Spec.Version, fingerprint)
	for _, uid := range ids {
		identity = append(identity, 0)
		identity = append(identity, uid...)
	}
	return fmt.Sprintf("v1:%x", sha256.Sum256(identity))
}

// Keep claim identity stable across API list order and reject duplicate ordinals.
func retainedClaimIDs(c *api.OpenBaoCluster, name string, claims []metav1.PartialObjectMetadata) []types.UID {
	ids := make([]types.UID, len(claims))
	for i := range claims {
		pvc := &claims[i]
		n, ok := resourceidentity.DataClaimOrdinal(name, pvc.Name)
		if !ok || n >= int64(len(ids)) || ids[n] != "" || pvc.UID == "" || !pvc.DeletionTimestamp.IsZero() ||
			!resourceownership.HasOwnerUIDAnnotation(pvc, c) || pvc.CreationTimestamp.Before(&c.CreationTimestamp) {
			return nil
		}
		ids[n] = pvc.UID
	}
	return ids
}

// Never issue a checkpoint for a pending target, even on an otherwise
// healthy pool with the requested size.
func (spec StatefulSetSpec) adoptedBy(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, content string) bool {
	return settledPool(c) && portworkload.InstalledPool(c, sts, spec.Pool) && portworkload.CurrentReplicasReady(sts) &&
		sts.Status.UpdatedReplicas == spec.Replicas && *sts.Spec.Replicas == spec.Replicas && sts.Status.CurrentRevision != "" &&
		sts.Status.CurrentRevision == sts.Status.UpdateRevision && !configChanged(sts, content)
}

// A converged, owned publication can establish a baseline on adoption without
// touching its Pods. Recheck the pool only after a publication or request change.
func (m *Manager) recordPool(ctx context.Context, c *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet, content string) error {
	if !spec.adoptedBy(c, sts, content) {
		return nil
	}
	proof := api.InstalledPool{StatefulSetUID: string(sts.UID), Generation: sts.Generation, RequestGeneration: c.Generation}
	if prior := installedPool(c, spec.Pool); prior != nil && prior.StatefulSetUID == proof.StatefulSetUID && prior.Generation == proof.Generation && prior.RequestGeneration == proof.RequestGeneration {
		return nil
	}
	ok, err := m.verifyInstalledPods(ctx, c, sts, &spec)
	if err != nil || !ok {
		return err
	}
	claims, err := resourceownership.RetainedData(ctx, m.reader, c, sts.Name)
	if err != nil {
		return err
	}
	proof.RecoveryID = spec.poolRecoveryID(c, content, m.platform, claims, sts)
	if proof.RecoveryID != "" {
		installed := c.Status.EnsureInstallation()
		if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
			installed.Readers = &proof
		} else {
			installed.Voters = &proof
		}
	}
	return nil
}

// Check the actual mounts and both image references before recording
// recovery. Missing or mixed Pods leave the previous checkpoint intact.
func (m *Manager) verifyInstalledPods(ctx context.Context, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec *StatefulSetSpec) (bool, error) {
	podSpec := &sts.Spec.Template.Spec
	init := workloadContainer(podSpec.InitContainers, configInitContainerName)
	volume, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || volume.ConfigMap == nil || init == nil || portworkload.OpenBaoContainerImage(podSpec) != getContainerImage(c, spec.Image) {
		return false, nil
	}
	spec.InitContainerImage = init.Image
	err := m.checkPoolPods(ctx, sts, func(_ int32, pod *corev1.Pod) bool {
		if pod == nil || !podUsesConfig(pod, sts, volume.ConfigMap) {
			return false
		}
		running := workloadContainer(pod.Spec.InitContainers, configInitContainerName)
		return running != nil && running.Image == init.Image
	})
	if errors.Is(err, portworkload.ErrVoterTemplateRolloutPending) {
		return false, nil
	}
	return err == nil, err
}
