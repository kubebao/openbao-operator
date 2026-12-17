package statusops

import (
	"strings"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Registration can omit a leading v even when it selects a distinct image
// tag. Use the running publication before initializing or correcting status.
func rollingRegistrationVersion(cluster *openbaov1alpha1.OpenBaoCluster, state *StatusState, observed string) string {
	if state == nil || state.RollingUpgradeInProgress || state.BlueGreenInProgress || cluster.Status.Upgrade != nil ||
		portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate {
		return observed
	}
	current := cluster.Status.CurrentVersion
	if observed == "" || (portworkload.VersionPrefixDiffers(cluster) && semver.SameVersion(observed, current)) {
		// A new template can still be locked over the old voters.
		observed = current
	}
	return portworkload.SettledVoterVersion(cluster, state.StatefulSet, observed)
}

// ReconcileCurrentVersion aligns CurrentVersion with observed workload version
// while preserving upgrade safety guards.
func ReconcileCurrentVersion(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, state *StatusState, observedVersion string) {
	if !cluster.Status.Initialized {
		return
	}

	if progress := cluster.Status.Upgrade; progress != nil && progress.CompletedAt != nil {
		if cluster.Status.CurrentVersion != progress.TargetVersion {
			cluster.Status.CurrentVersion = progress.TargetVersion
			logger.Info("Published completed rolling upgrade version", "version", progress.TargetVersion)
		}
		return
	}

	observedVersion = rollingRegistrationVersion(cluster, state, observedVersion)
	if cluster.Status.CurrentVersion == "" && observedVersion != "" {
		cluster.Status.CurrentVersion = observedVersion
		logger.Info("Set initial CurrentVersion from running pod labels", "version", observedVersion)
		return
	}

	if state == nil {
		return
	}

	if state.RollingUpgradeInProgress || state.BlueGreenInProgress {
		return
	}

	if cluster.Status.CurrentVersion == "" {
		fallbackVersion := strings.TrimSpace(cluster.Spec.Version)
		if fallbackVersion == "" {
			return
		}

		if portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyRollingUpdate {
			fallbackVersion = portworkload.SettledVoterVersion(cluster, state.StatefulSet, fallbackVersion)
		}
		cluster.Status.CurrentVersion = fallbackVersion
		logger.Info("Set initial CurrentVersion from cluster spec after initialization because pod version labels are unavailable", "version", fallbackVersion)
		return
	}

	if observedVersion == "" || cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion == observedVersion {
		return
	}

	change, err := upgrade.CompareVersions(cluster.Status.CurrentVersion, observedVersion)
	if err != nil {
		logger.V(1).Info("Skipping CurrentVersion correction due to unparsable version",
			"currentVersion", cluster.Status.CurrentVersion,
			"observedVersion", observedVersion,
			"error", err)
		return
	}
	if change == upgrade.VersionChangeDowngrade {
		logger.V(1).Info("Ignoring CurrentVersion regression from pod labels",
			"currentVersion", cluster.Status.CurrentVersion,
			"observedVersion", observedVersion)
		return
	}

	from := cluster.Status.CurrentVersion
	cluster.Status.CurrentVersion = observedVersion
	logger.Info("Corrected CurrentVersion from running pod labels",
		"fromVersion", from,
		"toVersion", observedVersion)
}

// MaybeAdvanceCurrentVersionForBlueGreen updates CurrentVersion when blue/green
// status indicates completion and observed version checks pass.
func MaybeAdvanceCurrentVersionForBlueGreen(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, observedVersion string) {
	if cluster.Status.BlueGreen == nil ||
		cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseIdle ||
		cluster.Status.CurrentVersion == "" ||
		cluster.Status.CurrentVersion == cluster.Spec.Version ||
		upgrade.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
		return
	}

	currentSpecRevision := upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
	if cluster.Status.BlueGreen.BlueRevision != currentSpecRevision {
		return
	}

	if observedVersion != "" && strings.TrimSpace(observedVersion) != strings.TrimSpace(cluster.Spec.Version) {
		logger.V(1).Info("BlueGreen revision matches but running pods do not report target version; skipping CurrentVersion update",
			"observedVersion", observedVersion,
			"targetVersion", cluster.Spec.Version,
			"revision", currentSpecRevision)
		return
	}

	from := cluster.Status.CurrentVersion
	cluster.Status.CurrentVersion = cluster.Spec.Version
	logger.Info("Detected BlueGreen upgrade completion, updated CurrentVersion",
		"fromVersion", from,
		"toVersion", cluster.Spec.Version,
		"revision", currentSpecRevision)
}

// ShouldWarnSelfInitDisabled reports whether status reconciliation should emit
// the root-token warning.
func ShouldWarnSelfInitDisabled(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Spec.SelfInit == nil || !cluster.Spec.SelfInit.Enabled
}

// ObservedVersionFromPods derives an observed OpenBao version from pod labels.
func ObservedVersionFromPods(state *StatusState) string {
	if state == nil || len(state.Pods) == 0 {
		return ""
	}

	// Prefer leader version when leadership is unambiguous.
	if state.LeaderCount == 1 && strings.TrimSpace(state.LeaderName) != "" {
		for i := range state.Pods {
			pod := &state.Pods[i]
			if pod.Name == state.LeaderName {
				if pod.Labels != nil {
					if raw, ok := pod.Labels[portopenbao.LabelVersion]; ok {
						v := strings.TrimSpace(raw)
						if v != "" {
							return v
						}
					}
				}
				break
			}
		}
	}

	if state.Pod0 != nil && state.Pod0.Labels != nil {
		if raw, ok := state.Pod0.Labels[portopenbao.LabelVersion]; ok {
			v := strings.TrimSpace(raw)
			if v != "" {
				return v
			}
		}
	}

	var candidate string
	for i := range state.Pods {
		pod := &state.Pods[i]
		if pod.Labels == nil {
			return ""
		}
		raw, ok := pod.Labels[portopenbao.LabelVersion]
		if !ok {
			return ""
		}
		v := strings.TrimSpace(raw)
		if v == "" {
			return ""
		}
		if candidate == "" {
			candidate = v
			continue
		}
		if candidate != v {
			return ""
		}
	}
	return candidate
}
