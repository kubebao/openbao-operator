package openbaocluster

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// RegisterVersion establishes the first baseline and consumes legacy
// publications. A running upgrade owns its target through completion.
func (a *Applications) RegisterVersion(ctx context.Context, cluster *api.OpenBaoCluster) (bool, error) {
	if !needsRegistration(cluster) {
		return false, nil
	}
	if a == nil || a.config.Client == nil {
		return false, fmt.Errorf("version registration requires a client")
	}
	reader := a.config.APIReader
	if reader == nil {
		reader = a.config.Client
	}
	if !a.mayNeedVersionChange(ctx, cluster) {
		return false, nil
	}
	target := cluster.DeepCopy()
	sts, observed, err := registrationEvidence(ctx, reader, target)
	if err != nil || sts == nil {
		return false, err
	}
	version := registrationVersion(target, sts, observed)
	if version == "" || version == cluster.Status.CurrentVersion {
		return false, nil
	}
	return true, a.writeVersion(ctx, reader, cluster, version, target.Status.BlueGreen)
}

// Initialization can finish before the first upgrade reconciliation records
// the bootstrap revision. Recover it on the private registration copy so the
// version and revision come from one publication and reach status together.
func registrationPublication(ctx context.Context, reader client.Reader, target *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	if set, err := upgrade.AdoptLegacyBlue(ctx, reader, target); set != nil || err != nil {
		return set, err
	}
	if target.Status.ServingVoters() == nil && target.Status.CurrentVersion == "" && target.Status.BlueGreen == nil && target.Status.AcceptedUpgradeStrategy != api.UpdateStrategyRollingUpdate {
		sts, blue, err := workload.InitialBluePool(ctx, reader, target)
		if err != nil || blue != nil || target.Status.AcceptedUpgradeStrategy == api.UpdateStrategyBlueGreen {
			target.Status.BlueGreen = blue
			return sts, err
		}
	}
	return voterPublication(ctx, reader, target)
}

// The cache may postpone a spelling correction. Confirm each change
// against a direct read before writing it.
func (a *Applications) mayNeedVersionChange(ctx context.Context, cluster *api.OpenBaoCluster) bool {
	if cluster.Status.CurrentVersion == "" || portworkload.EffectiveStrategy(cluster) != api.UpdateStrategyRollingUpdate {
		return true
	}
	sts, err := voterPublication(ctx, a.config.Client, cluster)
	return err != nil || portworkload.SettledVoterVersion(cluster, sts, cluster.Status.CurrentVersion) != cluster.Status.CurrentVersion
}

func (a *Applications) writeVersion(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, version string, blue *api.BlueGreenStatus) error {
	err := adminopsstatus.MutateWithReader(ctx, reader, a.config.Client, cluster, func(live *api.OpenBaoCluster) error {
		if live.Generation != cluster.Generation || live.DeletionTimestamp != nil || live.Spec.Paused ||
			live.Annotations[constants.AnnotationRestoreHold] != "" || live.Status.CurrentVersion != cluster.Status.CurrentVersion ||
			!needsRegistration(live) || !upgrade.SameStrategyState(&live.Status, &cluster.Status) {
			return fmt.Errorf("installation changed before version registration")
		}
		live.Status.CurrentVersion = version
		live.Status.BlueGreen = blue
		if live.Status.ServingVoters() == nil {
			pool := portworkload.ServingVoterPool(&live.Status)
			live.Status.SetServingVoters(&pool)
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return fmt.Errorf("register installation version: %w", err)
	}
	if cluster.Status.CurrentVersion != version {
		return fmt.Errorf("version registration changed before read-back")
	}
	return nil
}

// A missing baseline is different from an unchanged version. Preserve the
// publication and let a later read recover the installed version.
func awaitingVersion(cluster *api.OpenBaoCluster) bool {
	return needsRegistration(cluster) && cluster.Status.CurrentVersion == ""
}

func needsRegistration(cluster *api.OpenBaoCluster) bool {
	if cluster == nil || !cluster.Status.Initialized || cluster.Status.Upgrade != nil {
		return false
	}
	if bg := cluster.Status.BlueGreen; bg != nil && bg.Phase != "" && bg.Phase != api.PhaseIdle {
		return false
	}
	if portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate {
		return true
	}
	target := upgrade.BlueGreenCompletionVersion(cluster)
	return cluster.Status.CurrentVersion == "" || (target != "" && target != cluster.Status.CurrentVersion)
}

func voterPublication(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}
	var sts appsv1.StatefulSet
	if err := reader.Get(ctx, key, &sts); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if sts.UID == "" || sts.DeletionTimestamp != nil || !resourceownership.HasControllerOwnerReference(&sts, cluster) {
		return nil, nil
	}
	return &sts, nil
}

func registrationEvidence(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (*appsv1.StatefulSet, string, error) {
	sts, err := registrationPublication(ctx, reader, cluster)
	if err != nil || sts == nil || (cluster.Status.CurrentVersion != "" && portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate) {
		return sts, "", err
	}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterPodName(cluster, 0)}
	var pod corev1.Pod
	if err := reader.Get(ctx, key, &pod); err != nil {
		return sts, "", client.IgnoreNotFound(err)
	}
	if pod.DeletionTimestamp != nil || pod.UID == "" || !resourceownership.IsStatefulSetPod(&pod, sts) {
		return sts, "", nil
	}
	return sts, pod.Labels[portopenbao.LabelVersion], nil
}

func registrationVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, observed string) string {
	current := cluster.Status.CurrentVersion
	if target := upgrade.BlueGreenCompletionVersion(cluster); target != "" {
		if observed == "" || portopenbao.MatchesVersionLabel(observed, target) {
			return target
		}
		return current
	}
	if current != "" {
		if portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate {
			return portworkload.SettledVoterVersion(cluster, sts, current)
		}
		return current
	}
	return initialVersion(cluster, sts, observed)
}

// Prefer the spelling of the published version. Registration can drop a
// leading v and replace a build metadata separator with a hyphen.
func initialVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, observed string) string {
	if sts == nil {
		return ""
	}
	full := portworkload.InitialVoterVersion(cluster, sts, observed != "")
	if observed == "" || portopenbao.MatchesVersionLabel(observed, full) {
		return full
	}
	declared := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	if declared != "" && !portopenbao.MatchesVersionLabel(observed, declared) {
		return ""
	}
	if _, err := semver.Parse(observed); err != nil {
		return ""
	}
	return portworkload.SettledVoterVersion(cluster, sts, observed)
}
