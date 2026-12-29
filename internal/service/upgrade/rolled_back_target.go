package upgrade

import (
	"fmt"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RequestedGreenRevision preserves the distinction between an omitted image
// and an explicit reference when naming and comparing Green targets.
func RequestedGreenRevision(spec *api.OpenBaoClusterSpec) string {
	return portworkload.OpenBaoClusterRevision(spec.Version, spec.Image, spec.Replicas)
}

func heldRevision(status *api.OpenBaoClusterStatus) string {
	if status.ControllerState == nil {
		return ""
	}
	return status.ControllerState.RolledBackRevision
}

// RolledBackTarget reports whether the current request selects a discarded
// Green revision. Changes to other settings do not authorize a retry.
func RolledBackTarget(spec *api.OpenBaoClusterSpec, status *api.OpenBaoClusterStatus) bool {
	held := heldRevision(status)
	return held != "" && status.CurrentVersion != spec.Version && held == RequestedGreenRevision(spec)
}

// Record the discarded target and the receipt for any premature retry in
// the same write that returns Blue to Idle. A withdrawal or replacement can
// arrive while Green is being removed. Use the request at commit time.
func recordRollback(before *api.OpenBaoClusterStatus, live *api.OpenBaoCluster, pending *RequestAcknowledgements) {
	bg := before.BlueGreen
	if bg == nil || live.Status.CurrentVersion == live.Spec.Version ||
		bg.GreenRevision != RequestedGreenRevision(&live.Spec) {
		return
	}
	if live.Status.ControllerState == nil {
		live.Status.ControllerState = &api.ClusterControllerState{}
	}
	live.Status.ControllerState.RolledBackRevision = bg.GreenRevision
	pending.Retry = Requests(live).Retry
}

// A release relies on a particular request. A concurrent edit can cancel a
// retry or reinstate the discarded revision before the write reaches the API.
func releaseRollback(before, decided, live *api.OpenBaoCluster) error {
	held := heldRevision(&before.Status)
	if held == "" || heldRevision(&decided.Status) != "" {
		return nil
	}
	if live.Generation != before.Generation || live.Status.CurrentVersion != before.Status.CurrentVersion ||
		heldRevision(&live.Status) != held || !live.DeletionTimestamp.IsZero() {
		return fmt.Errorf("blue/green rollback request changed before release")
	}
	live.Status.ControllerState.RolledBackRevision = ""
	return nil
}
