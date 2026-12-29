package adapter

import (
	"encoding/json"
	"math"
	"slices"

	"github.com/kubebao/openbao-operator/client/evidence"
)

// objectAt returns the object at path and its presence state. A missing final
// key is absent; a missing ancestor is unknown.
func objectAt(raw map[string]any, path ...string) (map[string]any, evidence.ObjectState) {
	var cursor any = raw
	for i, key := range path {
		parent, ok := cursor.(map[string]any)
		if !ok {
			return nil, evidence.ObjectInvalid
		}
		value, found := parent[key]
		if !found {
			if i == len(path)-1 {
				return nil, evidence.ObjectAbsent
			}
			return nil, evidence.ObjectUnknown
		}
		cursor = value
	}
	if cursor == nil {
		return nil, evidence.ObjectNull
	}
	if object, ok := cursor.(map[string]any); ok {
		return object, evidence.ObjectReported
	}
	return nil, evidence.ObjectInvalid
}

// annotation projects one approved key. A null annotation map has no keys;
// malformed maps and null values for present keys remain invalid.
func annotation(root map[string]any, key string) evidence.Text {
	fields, state := objectAt(root, "metadata", "annotations")
	if state == evidence.ObjectInvalid {
		return evidence.Text{State: evidence.ValueInvalid}
	}
	return text(fields, false, key)
}

// childObject returns a nested object, which is unknown unless its parent was reported.
func childObject(parent evidence.ObjectState, raw map[string]any, path ...string) (map[string]any, evidence.ObjectState) {
	if parent != evidence.ObjectReported {
		return nil, evidence.ObjectUnknown
	}
	return objectAt(raw, path...)
}

// enumText projects an identifier restricted to allowed values.
func enumText(raw map[string]any, allowed []string, path ...string) evidence.Text {
	value := text(raw, true, path...)
	if value.Value != nil && !slices.Contains(allowed, *value.Value) {
		return evidence.Text{State: evidence.ValueInvalid}
	}
	return value
}

// digest projects a sha256 snapshot digest.
func digest(raw map[string]any, path ...string) evidence.Text {
	value := text(raw, false, path...)
	if value.Value != nil && !evidence.ValidSnapshotDigest(*value.Value) {
		return evidence.Text{State: evidence.ValueInvalid}
	}
	return value
}

// sizeBytes projects a nonnegative byte count.
func sizeBytes(raw map[string]any, path ...string) evidence.Integer {
	value := integer(raw, path...)
	if value.Value != nil && *value.Value < 0 {
		return evidence.Integer{State: evidence.ValueInvalid}
	}
	return value
}

// ordinals projects a bounded, unique set of int32 ordinals in ascending order.
func ordinals(raw map[string]any, limit int, path ...string) evidence.Ordinals {
	value, state := field(raw, path...)
	if state != evidence.ValueReported {
		return evidence.Ordinals{State: state}
	}
	items, ok := value.([]any)
	if !ok || len(items) > limit {
		return evidence.Ordinals{State: evidence.ValueInvalid}
	}
	result := evidence.Ordinals{State: evidence.ValueReported, Values: []int64{}}
	seen := map[int64]bool{}
	for _, item := range items {
		number, ok := item.(json.Number)
		if !ok {
			return evidence.Ordinals{State: evidence.ValueInvalid}
		}
		parsed, err := number.Int64()
		if err != nil || parsed < 0 || parsed > math.MaxInt32 || seen[parsed] {
			return evidence.Ordinals{State: evidence.ValueInvalid}
		}
		seen[parsed] = true
		result.Values = append(result.Values, parsed)
	}
	slices.Sort(result.Values)
	return result
}

func projectControllerError(raw map[string]any, state evidence.ObjectState) evidence.ControllerError {
	return evidence.ControllerError{
		State:  state,
		Reason: text(raw, true, "reason"),
		At:     timestamp(raw, "at"),
	}
}

func projectRestoreTest(raw map[string]any, state evidence.ObjectState, limit int) evidence.RestoreTest {
	_, active := childObject(state, raw, "active")
	last, lastState := childObject(state, raw, "last")
	return evidence.RestoreTest{
		State:          state,
		Active:         active,
		Last:           lastState,
		LastOutcome:    enumText(last, []string{"Passed", "Failed"}, "outcome"),
		LastReason:     text(last, true, "reason"),
		LastSuccessAt:  timestamp(raw, "lastSuccessTime"),
		FinishedAt:     timestamp(last, "finishedAt"),
		SnapshotKey:    snapshotKey(last, "key"),
		SnapshotDigest: digest(last, "digest"),
		Conditions:     projectConditions(raw, limit, "conditions"),
	}
}

func projectBackup(root map[string]any, limit int) evidence.Backup {
	_, configuration := objectAt(root, "spec", "backup")
	raw, state := objectAt(root, "status", "backup")
	test, testState := childObject(state, raw, "restoreTest")
	return evidence.Backup{
		Configuration:       configuration,
		State:               state,
		LastSuccessAt:       timestamp(raw, "lastBackupTime"),
		LastAttemptAt:       timestamp(raw, "lastAttemptTime"),
		NextScheduledAt:     timestamp(raw, "nextScheduledBackup"),
		ConsecutiveFailures: count(raw, "consecutiveFailures"),
		LastFailureReason:   text(raw, true, "lastFailureReason"),
		LastFailureAt:       timestamp(raw, "lastFailureTime"),
		SizeBytes:           sizeBytes(raw, "lastBackupSize"),
		SnapshotKey:         snapshotKey(raw, "lastBackupName"),
		SnapshotDigest:      digest(raw, "latestSnapshot", "digest"),
		RestoreTest:         projectRestoreTest(test, testState, limit),
	}
}

func projectUpgrade(root map[string]any, limit int) evidence.Upgrade {
	raw, state := objectAt(root, "status", "upgrade")
	failure, failureState := childObject(state, raw, "failure")
	return evidence.Upgrade{
		State:            state,
		ExecutionID:      text(raw, true, "executionID"),
		TargetVersion:    version(raw, "targetVersion"),
		FromVersion:      version(raw, "fromVersion"),
		StartedAt:        timestamp(raw, "startedAt"),
		CurrentPartition: count(raw, "currentPartition"),
		CompletedPods:    ordinals(raw, limit, "completedPods"),
		Failure:          projectControllerError(failure, failureState),
	}
}

func projectBlueGreen(root map[string]any) evidence.BlueGreen {
	raw, state := objectAt(root, "status", "blueGreen")
	phases := []string{
		"Idle",
		"DeployingGreen",
		"JoiningMesh",
		"Syncing",
		"Promoting",
		"DemotingBlue",
		"Cleanup",
		"RestoringReadReplicas",
		"RollingBack",
		"RollbackCleanup",
	}
	return evidence.BlueGreen{
		State:           state,
		Phase:           enumText(raw, phases, "phase"),
		OperationID:     text(raw, true, "operationID"),
		BlueRevision:    projectBlueGreenRevision(raw, "blueRevision"),
		GreenRevision:   projectBlueGreenRevision(raw, "greenRevision"),
		GreenVersion:    version(raw, "greenVersion"),
		StartedAt:       timestamp(raw, "startTime"),
		JobFailureCount: count(raw, "jobFailureCount"),
		LastFailedJob:   text(raw, true, "lastJobFailure"),
	}
}

func projectBlueGreenRevision(raw map[string]any, field string) evidence.Text {
	value := text(raw, false, field)
	if evidence.ValidateWorkloadRevision(value) != nil {
		return evidence.Text{State: evidence.ValueInvalid}
	}
	return value
}

func projectOperationLock(root map[string]any) evidence.OperationLock {
	raw, state := objectAt(root, "status", "operationLock")
	return evidence.OperationLock{
		State:      state,
		Operation:  enumText(raw, []string{"Upgrade", "Backup", "Restore"}, "operation"),
		Holder:     text(raw, true, "holder"),
		AcquiredAt: timestamp(raw, "acquiredAt"),
		RenewedAt:  timestamp(raw, "renewedAt"),
	}
}

func projectBreakGlass(root map[string]any) evidence.BreakGlass {
	raw, state := objectAt(root, "status", "breakGlass")
	return evidence.BreakGlass{
		State:     state,
		Active:    boolean(raw, "active"),
		Reason:    enumText(raw, []string{"RollbackConsensusRepairFailed", "RollbackCleanupPeerRemovalFailed"}, "reason"),
		EnteredAt: timestamp(raw, "enteredAt"),
	}
}

func projectOperationalFields(root map[string]any, result *evidence.Cluster, limits ProjectionLimits) {
	result.Backup = projectBackup(root, limits.MaxConditions)
	result.Upgrade = projectUpgrade(root, limits.MaxEntries)
	result.BlueGreen = projectBlueGreen(root)
	result.OperationLock = projectOperationLock(root)
	result.BreakGlass = projectBreakGlass(root)
	readSpec, readConfiguration := objectAt(root, "spec", "readReplicas")
	readStatus, readState := objectAt(root, "status", "readReplicas")
	result.ReadReplicas = evidence.ReplicaCounts{
		Configuration: readConfiguration,
		State:         readState,
		Desired:       count(readSpec, "replicas"),
		Ready:         count(readStatus, "readyReplicas"),
	}
	maintenance, maintenanceState := objectAt(root, "spec", "maintenance")
	result.Maintenance = evidence.Maintenance{State: maintenanceState, Enabled: boolean(maintenance, "enabled")}
	result.RestoreOrigin = annotation(root, "openbao.org/restore-origin")
	result.RestoreHold = annotation(root, "openbao.org/restore-hold")
	legacy, legacyState := objectAt(root, "status", "restore")
	result.LegacyRestore = evidence.LegacyRestore{
		State:              legacyState,
		Name:               text(legacy, true, "name"),
		UID:                text(legacy, true, "uid"),
		RestartCompletedAt: timestamp(legacy, "restartCompletedAt"),
	}
	workload, workloadState := objectAt(root, "status", "workload", "lastError")
	admin, adminState := objectAt(root, "status", "adminOps", "lastError")
	result.WorkloadError = projectControllerError(workload, workloadState)
	result.AdminOpsError = projectControllerError(admin, adminState)
}
