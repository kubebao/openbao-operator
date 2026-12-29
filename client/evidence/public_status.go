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
	if u.StartedAt != nil && !validInstant(*u.StartedAt) ||
		u.FinishedAt != nil && (!validInstant(*u.FinishedAt) || u.StartedAt != nil && u.FinishedAt.Before(*u.StartedAt)) {
		return ErrInvalidEvidence
	}
	if active {
		if u.Outcome != "" || u.FinishedAt != nil || !u.validStage() {
			return ErrInvalidEvidence
		}
	} else if u.Stage != "" || !slices.Contains([]string{"Succeeded", "Failed", "RolledBack", "Cancelled"}, u.Outcome) {
		return ErrInvalidEvidence
	}
	return nil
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
