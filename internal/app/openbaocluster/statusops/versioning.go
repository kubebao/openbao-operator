package statusops

import (
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
