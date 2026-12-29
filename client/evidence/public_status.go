package evidence

import (
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/client/internal/statusvalue"
)

// ActiveVoters supplements ReadyReplicas with observations of the active voter pool.
// Version comes from service registration. ObservedVersion is the installed version.
type ActiveVoters struct {
	UpdatedReplicas Integer `json:"updatedReplicas"`
	Initialized     Boolean `json:"initialized"`
	Version         Text    `json:"version"`
	SealedReplicas  Integer `json:"sealedReplicas"`
	ReportedLeader  Text    `json:"reportedLeader"`
}

// UpgradeRecord is either the active stage or a completed outcome. Its identity
// describes one attempt and does not establish that the current request finished.
type UpgradeRecord struct {
	State         ObjectState `json:"state"`
	ExecutionID   string      `json:"executionID,omitempty"`
	Strategy      string      `json:"strategy,omitempty"`
	FromVersion   string      `json:"fromVersion,omitempty"`
	TargetVersion string      `json:"targetVersion,omitempty"`
	Stage         string      `json:"stage,omitempty"`
	Outcome       string      `json:"outcome,omitempty"`
	StartedAt     *time.Time  `json:"startedAt,omitempty"`
	FinishedAt    *time.Time  `json:"finishedAt,omitempty"`
}

// Validate checks an active or completed upgrade record, including on replay.
func (u *UpgradeRecord) Validate(active bool) error {
	if u == nil || *u == (UpgradeRecord{State: ObjectInvalid}) {
		return nil
	}
	if u.State != ObjectReported || !statusvalue.Identifier(u.ExecutionID) ||
		!validUpgradeVersion(u.FromVersion) || !validUpgradeVersion(u.TargetVersion) ||
		(u.Strategy != "RollingUpdate" && u.Strategy != "BlueGreen") {
		return ErrInvalidEvidence
	}
	if !u.validTimes() || !u.validProgress(active) {
		return ErrInvalidEvidence
	}
	return nil
}

func (u UpgradeRecord) validTimes() bool {
	if u.StartedAt != nil && !validInstant(*u.StartedAt) {
		return false
	}
	return u.FinishedAt == nil || validInstant(*u.FinishedAt) &&
		(u.StartedAt == nil || !u.FinishedAt.Before(*u.StartedAt))
}

func (u UpgradeRecord) validProgress(active bool) bool {
	if active {
		return u.Outcome == "" && u.FinishedAt == nil && u.validStage()
	}
	if u.Stage != "" {
		return false
	}
	if u.Outcome == "RolledBack" {
		return u.Strategy == "BlueGreen"
	}
	return slices.Contains([]string{"Succeeded", "Failed", "Cancelled"}, u.Outcome)
}

// UpgradeFailure returns the most recent reported failure if the last attempt
// failed. Older controllers expose only the rolling checkpoint. An incomplete
// record must not reinstate a checkpoint from a different execution.
func (c Cluster) UpgradeFailure() (reason string, at *time.Time) {
	if last := c.LastUpgrade; last != nil {
		if last.State == ObjectReported && last.Outcome == "Failed" {
			return last.Outcome, last.FinishedAt
		}
		return "", nil
	}
	if c.Upgrade.State != ObjectReported || c.Upgrade.Failure.State != ObjectReported {
		return "", nil
	}
	return c.Upgrade.Failure.Reason.Reported(), c.Upgrade.Failure.At.Value
}

func validUpgradeVersion(s string) bool {
	return len(s) <= MaxNameLength && statusvalue.Version(s)
}

func (u UpgradeRecord) validStage() bool {
	if u.Strategy == "RollingUpdate" {
		return u.Stage == "UpdatingVoters"
	}
	return slices.Contains([]string{"Preparing", "Syncing", "AwaitingPromotion", "Promoting", "Cleanup", "RollingBack"}, u.Stage)
}

// ConflictingUpgrade reports whether one attempt is both active and finished.
func (c Cluster) ConflictingUpgrade() bool {
	return c.ActiveUpgrade != nil && c.LastUpgrade != nil && c.ActiveUpgrade.ExecutionID != "" &&
		c.ActiveUpgrade.ExecutionID == c.LastUpgrade.ExecutionID
}

func (c Cluster) validatePublicStatus() error {
	if c.ConflictingUpgrade() {
		return ErrInvalidEvidence
	}
	v := c.Voters
	if c.Reference.Identity.Group != "kubebao.org" && (v != nil || c.ActiveUpgrade != nil || c.LastUpgrade != nil) {
		return ErrInvalidEvidence
	}
	if err := checkFields(
		fieldCheck{"activeUpgrade", c.ActiveUpgrade.Validate(true)},
		fieldCheck{"lastUpgrade", c.LastUpgrade.Validate(false)},
	); err != nil || v == nil {
		return err
	}
	if c.ReadyReplicas.State == ValueImplied || v.Initialized.State == ValueImplied ||
		v.ReportedLeader.Value != nil && !statusvalue.Identifier(*v.ReportedLeader.Value) ||
		v.Version.Value != nil && !validUpgradeVersion(*v.Version.Value) {
		return ErrInvalidEvidence
	}
	return checkFields(
		fieldCheck{"voters.updatedReplicas", validateCount(v.UpdatedReplicas)},
		fieldCheck{"voters.initialized", v.Initialized.Validate()},
		fieldCheck{"voters.version", v.Version.Validate()},
		fieldCheck{"voters.sealedReplicas", validateCount(v.SealedReplicas)},
		fieldCheck{"voters.reportedLeader", v.ReportedLeader.Validate()},
	)
}
