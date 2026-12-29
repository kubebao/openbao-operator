package adapter

import "github.com/kubebao/openbao-operator/client/evidence"

// Prefer a single readiness source. A missing count in a structured observation
// means unknown, even when the legacy field is zero or still has an older value.
func projectPublicStatus(root map[string]any, c *evidence.Cluster) {
	if c.Reference.Identity.Group != "kubebao.org" {
		return
	}
	_, voters := field(root, "status", "voters")
	_, server := field(root, "status", "openbao")
	if voters != evidence.ValueUnknown || server != evidence.ValueUnknown || c.Conditions.Find("VoterTemplateCurrent") != nil {
		c.ReadyReplicas = count(root, "status", "voters", "readyReplicas")
		c.Voters = &evidence.ActiveVoters{
			UpdatedReplicas: count(root, "status", "voters", "updatedReplicas"),
			Initialized:     boolean(root, "status", "openbao", "initialized"),
			ReportedLeader:  text(root, true, "status", "openbao", "reportedLeader"),
			Version:         version(root, "status", "openbao", "version"),
			SealedReplicas:  count(root, "status", "openbao", "sealedReplicas"),
		}
	}
	c.ActiveUpgrade = upgradeRecord(root, "active")
	c.LastUpgrade = upgradeRecord(root, "last")
	if c.ConflictingUpgrade() {
		c.ActiveUpgrade = &evidence.UpgradeRecord{State: evidence.ObjectInvalid}
		c.LastUpgrade = &evidence.UpgradeRecord{State: evidence.ObjectInvalid}
	}
}

func upgradeRecord(root map[string]any, fieldName string) *evidence.UpgradeRecord {
	raw, state := objectAt(root, "status", "operations", "upgrade", fieldName)
	if state == evidence.ObjectUnknown || state == evidence.ObjectAbsent {
		return nil
	}
	active := fieldName == "active"
	_, hasOutcome := raw["outcome"]
	_, hasStage := raw["stage"]
	if active && hasOutcome || !active && hasStage {
		return &evidence.UpgradeRecord{State: evidence.ObjectInvalid}
	}
	started, finished := timestamp(raw, "startedAt"), timestamp(raw, "finishedAt")
	u := &evidence.UpgradeRecord{
		StartedAt: started.Value, FinishedAt: finished.Value,
		State: state, ExecutionID: text(raw, true, "executionID").Reported(),
		Strategy:      text(raw, true, "strategy").Reported(),
		FromVersion:   version(raw, "fromVersion").Reported(),
		TargetVersion: version(raw, "targetVersion").Reported(),
		Stage:         text(raw, true, "stage").Reported(),
		Outcome:       text(raw, true, "outcome").Reported(),
	}
	if started.State == evidence.ValueInvalid || finished.State == evidence.ValueInvalid || u.Validate(active) != nil {
		return &evidence.UpgradeRecord{State: evidence.ObjectInvalid}
	}
	return u
}
