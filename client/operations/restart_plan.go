package operations

import (
	"errors"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

// ErrRestartBlocked reports a cluster whose state or strategy does not permit a guarded restart.
var ErrRestartBlocked = errors.New("restart is blocked or unsupported by the supplied evidence")

// RestartPlan binds a new runtime marker to one observed target and revision.
// It grants no permission and does not establish rollout or application health.
type RestartPlan struct {
	Contract     adapter.Contract     `json:"contract"`
	Target       evidence.Reference   `json:"target"`
	Generation   evidence.Integer     `json:"generation"`
	RuntimeState evidence.ObjectState `json:"runtimeState"`
	RestartAt    string               `json:"restartAt"`
}

// PrepareRestart requires a new RFC3339 marker and known, unrestricted rolling
// strategy. Callers generate the marker once and retain it after unknown outcomes.
func PrepareRestart(cluster evidence.Cluster, contract adapter.Contract, marker string) (RestartPlan, error) {
	if err := cluster.Validate(); err != nil {
		return RestartPlan{}, invalidPlan("cluster", err)
	}
	if cluster.DeletionTimestamp.State != evidence.ValueUnknown {
		return RestartPlan{}, invalidPlan("cluster.deletionTimestamp", nil)
	}
	if cluster.Runtime.RestartAt.State == evidence.ValueInvalid {
		return RestartPlan{}, invalidPlan("cluster.runtime.restartAt", nil)
	}
	if restartRestricted(cluster) {
		return RestartPlan{}, ErrRestartBlocked
	}
	if current := cluster.Runtime.RestartAt.Value; current != nil && strings.TrimSpace(*current) == marker {
		return RestartPlan{}, invalidPlan("restartAt", nil)
	}
	plan := RestartPlan{
		Contract:     contract,
		Target:       copyReference(cluster.Reference),
		Generation:   copyInteger(cluster.Generation),
		RuntimeState: cluster.Runtime.State,
		RestartAt:    marker,
	}
	if err := plan.Validate(); err != nil {
		return RestartPlan{}, err
	}
	return plan, nil
}

// restartRestricted reports whether the cluster state or strategy blocks a restart.
func restartRestricted(cluster evidence.Cluster) bool {
	return len(RestartBlockers(cluster)) != 0
}

func textEquals(value evidence.Text, expected string) bool {
	return value.State == evidence.ValueReported && value.Value != nil && *value.Value == expected
}

// Validate checks the control target, a bounded RFC 3339 marker, and a known runtime object state.
func (p RestartPlan) Validate() error {
	if err := validateControlTarget(p.Contract, p.Target, p.Generation); err != nil {
		return err
	}
	if len(p.RestartAt) > evidence.MaxNameLength {
		return invalidPlan("restartAt", nil)
	}
	marker, err := time.Parse(time.RFC3339Nano, p.RestartAt)
	if err != nil || marker.Year() < 1 || marker.Year() > 9999 {
		return invalidPlan("restartAt", nil)
	}
	switch p.RuntimeState {
	case evidence.ObjectAbsent, evidence.ObjectNull, evidence.ObjectReported:
		return nil
	default:
		return invalidPlan("runtimeState", nil)
	}
}
