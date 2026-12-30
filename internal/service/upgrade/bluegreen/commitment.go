package bluegreen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Only inputs that affect the Green workload belong to its identity. An
// approval or a backup schedule change must not replace the target.
type greenWorkload struct {
	config, image, init, hash string
}

func (m *Manager) resolveGreen(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) (greenWorkload, error) {
	image, initImage, err := m.prepareGreenStatefulSetImages(ctx, logger, c)
	if err != nil {
		return greenWorkload{}, err
	}
	return renderGreen(c, upgrade.RequestedGreenRevision(&c.Spec), image, initImage)
}

// Before deployment the whole proposal must still match. Once Green is
// pinned, new Pod settings wait for ordinary reconciliation. A change to
// either resolved image still replaces an unapproved target.
func (m *Manager) sameGreenTarget(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) (bool, error) {
	bg := c.Status.BlueGreen
	if bg.Commitment == nil {
		return true, nil
	}
	if bg.Commitment.GreenUID == "" {
		target, err := m.resolveGreen(ctx, logger, c)
		return target.hash == bg.Commitment.TargetHash, err
	}
	image, initImage, err := m.prepareGreenStatefulSetImages(ctx, logger, c)
	if err != nil || image != bg.GreenImage {
		return false, err
	}
	set, found, err := m.getGreenStatefulSet(ctx, c, bg.GreenRevision)
	if err != nil {
		return false, err
	}
	if !found || !matchesGreen(c, set) {
		return false, fmt.Errorf("cannot identify the deployed Green workload")
	}
	if err := checkGreenPublication(bg.Commitment, set); err != nil {
		return false, err
	}
	return initImage == portworkload.ConfigInitContainerImage(&set.Spec.Template.Spec), nil
}

// Bind the proposal to the resolved images and requested revision.
func renderGreen(c *api.OpenBaoCluster, revision, image, initImage string) (greenWorkload, error) {
	bg := c.Status.BlueGreen
	config, err := configuration.Render(c, greenRenderOptions(c, bg.BlueRevision))
	if err != nil {
		return greenWorkload{}, fmt.Errorf("render Green configuration: %w", err)
	}
	s := &c.Spec
	probes := s.Probes
	if portworkload.StartupProbeFailureThreshold(probes) == portworkload.DefaultStartupProbeFailureThreshold {
		probes = nil
	}
	inputs, err := json.Marshal(api.OpenBaoClusterSpec{
		Version: s.Version, Replicas: s.Replicas, ServiceAccount: s.ServiceAccount,
		PodMetadata: s.PodMetadata, ImagePullSecrets: s.ImagePullSecrets, Resources: s.Resources, Runtime: s.Runtime,
		Probes: probes, TLS: s.TLS, Storage: s.Storage, AuditFileStorage: s.AuditFileStorage,
		Plugins: s.Plugins, Unseal: s.Unseal, WorkloadHardening: s.WorkloadHardening, SecurityContext: s.SecurityContext, Profile: s.Profile,
	})
	if err != nil {
		return greenWorkload{}, fmt.Errorf("identify Green workload: %w", err)
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []string{string(c.UID), c.Status.CurrentVersion, bg.BlueRevision,
		bg.BlueControllerRevision, revision, config, image, initImage, string(inputs)}))
	return greenWorkload{config: config, image: image, init: initImage, hash: hex.EncodeToString(sum[:])}, nil
}

func verification(c *api.OpenBaoCluster) api.VerificationConfig {
	if u := c.Spec.Upgrade; u != nil && u.BlueGreen != nil && u.BlueGreen.Verification != nil {
		return *u.BlueGreen.Verification
	}
	return api.VerificationConfig{}
}

func syncDuration(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid MinSyncDuration: %w", err)
	}
	if d < 0 {
		return 0, fmt.Errorf("negative MinSyncDuration")
	}
	return d, nil
}

func promotionRequirements(c *api.OpenBaoCluster) (time.Duration, string, error) {
	v := verification(c)
	d, err := syncDuration(v.MinSyncDuration)
	if err != nil || v.PrePromotionHook == nil {
		return d, "", err
	}
	hook, err := validationHookSpecHash(v.PrePromotionHook)
	return d, hook, err
}

func (m *Manager) acceptGreen(logger logr.Logger, c *api.OpenBaoCluster, blue *appsv1.StatefulSet, target greenWorkload) error {
	bg := c.Status.BlueGreen
	if !ownedPool(c, blue, bg.BlueRevision) {
		return fmt.Errorf("cannot accept upgrade without the managed Blue voter pool")
	}
	d, hook, err := promotionRequirements(c)
	if err != nil {
		return err
	}
	auto, limit := rollbackSettings(c.Spec.Upgrade)
	bg.Commitment = &api.BlueGreenCommitment{
		BlueUID: blue.UID, TargetHash: target.hash, SnapshotRequired: blueGreenPreUpgradeSnapshotEnabled(c),
		HookSpecHash: hook, MinSyncDuration: d.String(), MaxJobFailures: limit,
		RollbackOnJobFailure:        auto.Enabled && auto.OnJobFailure,
		RollbackOnValidationFailure: auto.Enabled && auto.OnValidationFailure,
	}
	m.recordBlueGreenUpgradeStart(logger, c)
	return nil
}

// An operation prefix survives an older API server pruning the new fields.
// Such a checkpoint must never fall back to legacy request semantics.
func checkCommitment(bg *api.BlueGreenStatus) error {
	commit := bg.Commitment
	if commit == nil {
		if strings.HasPrefix(bg.OperationID, upgrade.BlueGreenCommitmentPrefix) {
			return fmt.Errorf("missing accepted BlueGreen commitment for %s", bg.OperationID)
		}
		return nil
	}
	if !strings.HasPrefix(bg.OperationID, upgrade.BlueGreenCommitmentPrefix) || commit.BlueUID == "" || commit.TargetHash == "" || commit.MaxJobFailures < 1 {
		return fmt.Errorf("invalid BlueGreen commitment for %s", bg.OperationID)
	}
	if commit.GreenUID == "" {
		if commit.GreenTemplateHash != "" || commit.GreenControllerRevision != "" {
			return fmt.Errorf("missing deployed Green UID for %s", bg.OperationID)
		}
	} else if !portworkload.ValidVoterFingerprint(commit.GreenTemplateHash) {
		return fmt.Errorf("invalid deployed Green template fingerprint for %s", bg.OperationID)
	}
	if bg.Phase == api.PhaseIdle {
		return nil
	}
	return checkDeployedState(bg)
}

func checkDeployedState(bg *api.BlueGreenStatus) error {
	commit := bg.Commitment
	if greenTargetRevision(bg) == "" || bg.GreenReplicas < 1 || bg.BlueReplicas < 1 || bg.GreenImage == "" || bg.GreenVersion == "" {
		return fmt.Errorf("incomplete BlueGreen target for %s", bg.OperationID)
	}
	if commit.SnapshotRequired && bg.PreUpgradeSnapshotJobName == "" {
		return fmt.Errorf("missing required snapshot for %s", bg.OperationID)
	}
	direction := upgrade.RecoveryForPhase(bg.Phase)
	if bg.Phase == api.PhaseDeployingGreen || direction == upgrade.RecoveryUnderway {
		return nil
	}
	if commit.GreenUID == "" || commit.GreenControllerRevision == "" {
		return fmt.Errorf("missing deployed Green identity for %s", bg.OperationID)
	}
	if direction == upgrade.RestoreSource || direction == upgrade.CompleteTarget {
		return checkAcceptedPromotion(bg)
	}
	return nil
}

func permittedRollback(c *api.OpenBaoCluster) (api.AutoRollbackConfig, int32) {
	auto, limit := rollbackSettings(c.Spec.Upgrade)
	if commit := c.Status.BlueGreen.Commitment; commit != nil {
		auto.OnJobFailure = auto.OnJobFailure && commit.RollbackOnJobFailure
		auto.OnValidationFailure = auto.OnValidationFailure && commit.RollbackOnValidationFailure
		limit = min(limit, commit.MaxJobFailures)
	}
	return auto, limit
}

// A required check cannot be removed or replaced. While the original
// snapshot is pending, the accepted requirements can still be strengthened.
func effectiveRequirements(c *api.OpenBaoCluster) (string, string, error) {
	bg := c.Status.BlueGreen
	commit := bg.Commitment
	duration, hook, err := promotionRequirements(c)
	if err != nil {
		return "", "", err
	}
	minimum, err := syncDuration(commit.MinSyncDuration)
	if err != nil {
		return "", "", err
	}
	if commit.HookSpecHash != "" && hook != commit.HookSpecHash {
		return "", "", fmt.Errorf("required Green validation hook changed after admission")
	}
	if blueGreenPreUpgradeSnapshotEnabled(c) && bg.PreUpgradeSnapshotJobName == "" && bg.Phase != api.PhaseIdle {
		return "", "", fmt.Errorf("cannot establish the required pre-upgrade snapshot after Green admission")
	}
	return max(minimum, duration).String(), hook, nil
}

// Persist a stronger requirement before using it.
func strengthenRequirements(c *api.OpenBaoCluster) (bool, error) {
	bg := c.Status.BlueGreen
	if bg == nil || bg.Commitment == nil || (bg.Phase != api.PhaseIdle && upgrade.RecoveryForPhase(bg.Phase) != upgrade.DiscardCandidate) {
		return false, nil
	}
	commit := bg.Commitment
	duration, hook, err := effectiveRequirements(c)
	if err != nil {
		return false, err
	}
	previous, manual := *commit, bg.ManualPromotionRequired
	auto, limit := permittedRollback(c)
	commit.MaxJobFailures = limit
	commit.RollbackOnJobFailure = auto.Enabled && auto.OnJobFailure
	commit.RollbackOnValidationFailure = auto.Enabled && auto.OnValidationFailure
	commit.HookSpecHash = hook
	commit.MinSyncDuration = duration
	bg.ManualPromotionRequired = requiresApproval(c)
	return previous != *commit || manual != bg.ManualPromotionRequired, nil
}
