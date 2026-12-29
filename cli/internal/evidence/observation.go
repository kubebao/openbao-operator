package evidence

import (
	"encoding/json"
	"time"

	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// Observation carries the typed facts of one cluster read and the status attention derived from them.
// Commands decide and render from Cluster. Only JSON output projects these facts into the v1 report.
type Observation struct {
	Cluster   *shared.Cluster `json:"-"`
	Attention []Attention     `json:"-"`
}

// MarshalJSON writes the v1 observation.
func (o Observation) MarshalJSON() ([]byte, error) { return json.Marshal(o.report()) }

// ObservationReport is the v1 JSON observation. It contains only fields approved for output.
// Pointers preserve the difference between missing values and reported zero/false.
// Empty message fields preserve the JSON layout while excluding all provider text.
type ObservationReport struct {
	CollectedAt            time.Time        `json:"collectedAt"`
	ResourceVersion        string           `json:"resourceVersion"`
	Qualification          string           `json:"qualification"`
	Generation             *int64           `json:"generation"`
	ObservedGeneration     *int64           `json:"observedGeneration"`
	GenerationCurrent      *bool            `json:"generationCurrent"`
	Phase                  string           `json:"phase"`
	DesiredVersion         string           `json:"desiredVersion"`
	ObservedVersion        string           `json:"observedVersion"`
	Voters                 Replicas         `json:"voters"`
	ReadReplicas           Replicas         `json:"readReplicas"`
	Available              *Condition       `json:"available"`
	Conditions             []Condition      `json:"conditions"`
	Paused                 *bool            `json:"paused"`
	MaintenanceEnabled     *bool            `json:"maintenanceEnabled"`
	MaintenancePropagation string           `json:"maintenancePropagation"`
	RestoreOrigin          string           `json:"restoreOrigin,omitempty"`
	RestoreHold            string           `json:"restoreHold"`
	OperationLock          *OperationLock   `json:"operationLock"`
	BreakGlass             *BreakGlass      `json:"breakGlass"`
	Backup                 *Backup          `json:"backup"`
	Upgrade                *Upgrade         `json:"upgrade"`
	BlueGreen              *BlueGreen       `json:"blueGreen"`
	LegacyRestore          *LegacyRestore   `json:"legacyRestore"`
	WorkloadError          *ControllerError `json:"workloadError"`
	AdminOpsError          *ControllerError `json:"adminOpsError"`
	Attention              []Attention      `json:"attention"`
	Limitations            []string         `json:"limitations"`
}

type Replicas struct {
	Desired *int64 `json:"desired"`
	Ready   *int64 `json:"ready"`
}

type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration *int64 `json:"observedGeneration"`
	LastTransitionTime string `json:"lastTransitionTime"`
	GenerationCurrent  *bool  `json:"generationCurrent"`
	Field              string `json:"field"`
}

type ControllerError struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	At      string `json:"at"`
}

type OperationLock struct {
	Operation  string `json:"operation"`
	Holder     string `json:"holder"`
	Message    string `json:"message"`
	AcquiredAt string `json:"acquiredAt"`
	RenewedAt  string `json:"renewedAt"`
}

type BreakGlass struct {
	Active    *bool  `json:"active"`
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	EnteredAt string `json:"enteredAt"`
}

type Backup struct {
	RestoreTest         *RestoreTestSummary `json:"restoreTest,omitempty"`
	LastBackupTime      string              `json:"lastBackupTime"`
	LastAttemptTime     string              `json:"lastAttemptTime"`
	NextScheduledBackup string              `json:"nextScheduledBackup"`
	ConsecutiveFailures *int64              `json:"consecutiveFailures"`
	LastFailureReason   string              `json:"lastFailureReason"`
	LastFailureMessage  string              `json:"lastFailureMessage"`
	LastFailureTime     string              `json:"lastFailureTime"`
}

type Upgrade struct {
	ExecutionID      string           `json:"executionID"`
	TargetVersion    string           `json:"targetVersion"`
	FromVersion      string           `json:"fromVersion"`
	StartedAt        string           `json:"startedAt"`
	CurrentPartition *int64           `json:"currentPartition"`
	CompletedPods    []int64          `json:"completedPods"`
	Failure          *ControllerError `json:"failure"`
}

type BlueGreen struct {
	Phase           string `json:"phase"`
	OperationID     string `json:"operationID"`
	GreenVersion    string `json:"greenVersion"`
	StartTime       string `json:"startTime"`
	JobFailureCount *int64 `json:"jobFailureCount"`
	LastJobFailure  string `json:"lastJobFailure"`
	RollbackReason  string `json:"rollbackReason"`
}

type LegacyRestore struct {
	Name               string `json:"name"`
	UID                string `json:"uid"`
	RestartCompletedAt string `json:"restartCompletedAt"`
}

// FormatTime returns the reported instant in UTC, or "" when none was reported.
func FormatTime(value shared.Timestamp) string {
	if value.Value == nil {
		return ""
	}
	return value.Value.UTC().Format(time.RFC3339Nano)
}

func acknowledged(state shared.GenerationState) *bool {
	switch state {
	case shared.GenerationCurrent:
		return new(true)
	case shared.GenerationStale, shared.GenerationInconsistent:
		return new(false)
	default:
		return nil
	}
}

// ReportConditions projects the conditions of one resource with their acknowledgement of its generation.
func ReportConditions(values shared.Conditions, generation shared.Integer) []Condition {
	result := []Condition{}
	for _, c := range values.Values {
		result = append(result, Condition{
			Type:               c.Type,
			Status:             string(c.Status),
			Reason:             c.Reason.Reported(),
			ObservedGeneration: c.ObservedGeneration.Value,
			LastTransitionTime: FormatTime(c.LastTransitionAt),
			GenerationCurrent:  acknowledged(c.Acknowledgement(generation)),
			Field:              "status.conditions[type=" + c.Type + "]",
		})
	}
	return result
}

func controllerError(value shared.ControllerError) *ControllerError {
	if value.State != shared.ObjectReported {
		return nil
	}
	return &ControllerError{Reason: value.Reason.Reported(), At: FormatTime(value.At)}
}

// Limitations states what a cluster observation cannot establish.
func Limitations() []string {
	return []string{
		"Projection uses inspected API semantics; discovery alone does not qualify an operator release.",
		"Collection time is not an operator heartbeat; condition transitions are not producer observation times.",
		"Cluster fields do not verify maintenance propagation or current restore progress.",
		"Provider messages are excluded, including verbose and JSON output.",
	}
}

func (o Observation) report() ObservationReport {
	source := o.Cluster
	report := ObservationReport{
		CollectedAt:        *source.Reference.CollectedAt.Value,
		ResourceVersion:    source.Reference.ResourceVersion.Reported(),
		Qualification:      "unqualified",
		Generation:         source.Generation.Value,
		ObservedGeneration: source.ObservedGeneration.Value,
		GenerationCurrent:  acknowledged(source.Acknowledgement()),
		Phase:              source.Phase.Reported(),
		DesiredVersion:     source.DesiredVersion.Reported(),
		ObservedVersion:    source.ObservedVersion.Reported(),
		Voters: Replicas{
			Desired: source.DesiredReplicas.Value,
			Ready:   source.ReadyReplicas.Value,
		},
		ReadReplicas:           Replicas{Desired: source.ReadReplicas.Desired.Value, Ready: source.ReadReplicas.Ready.Value},
		Paused:                 source.Paused.Value,
		MaintenanceEnabled:     source.Maintenance.Enabled.Value,
		MaintenancePropagation: "not_collected",
		RestoreOrigin:          source.RestoreOrigin.Reported(),
		RestoreHold:            source.RestoreHold.Reported(),
		WorkloadError:          controllerError(source.WorkloadError),
		AdminOpsError:          controllerError(source.AdminOpsError),
		Conditions:             ReportConditions(source.Conditions, source.Generation),
		Attention:              append([]Attention{}, o.Attention...),
		Limitations:            Limitations(),
	}
	for i := range report.Conditions {
		if report.Conditions[i].Type == "Available" {
			report.Available = &report.Conditions[i]
		}
	}
	if v := source.OperationLock; v.State == shared.ObjectReported {
		report.OperationLock = &OperationLock{
			Operation:  v.Operation.Reported(),
			Holder:     v.Holder.Reported(),
			AcquiredAt: FormatTime(v.AcquiredAt),
			RenewedAt:  FormatTime(v.RenewedAt),
		}
	}
	if v := source.BreakGlass; v.State == shared.ObjectReported {
		report.BreakGlass = &BreakGlass{Active: v.Active.Value, Reason: v.Reason.Reported(), EnteredAt: FormatTime(v.EnteredAt)}
	}
	if v := source.Backup; v.State == shared.ObjectReported {
		report.Backup = &Backup{
			RestoreTest:         SummarizeRestoreTest(v),
			LastBackupTime:      FormatTime(v.LastSuccessAt),
			LastAttemptTime:     FormatTime(v.LastAttemptAt),
			NextScheduledBackup: FormatTime(v.NextScheduledAt),
			ConsecutiveFailures: v.ConsecutiveFailures.Value,
			LastFailureReason:   v.LastFailureReason.Reported(),
			LastFailureTime:     FormatTime(v.LastFailureAt),
		}
	}
	if v := source.Upgrade; v.State == shared.ObjectReported {
		report.Upgrade = &Upgrade{
			ExecutionID:      v.ExecutionID.Reported(),
			TargetVersion:    v.TargetVersion.Reported(),
			FromVersion:      v.FromVersion.Reported(),
			StartedAt:        FormatTime(v.StartedAt),
			CurrentPartition: v.CurrentPartition.Value,
			CompletedPods:    v.CompletedPods.Values,
			Failure:          controllerError(v.Failure),
		}
	}
	if v := source.BlueGreen; v.State == shared.ObjectReported {
		report.BlueGreen = &BlueGreen{
			Phase:           v.Phase.Reported(),
			OperationID:     v.OperationID.Reported(),
			GreenVersion:    v.GreenVersion.Reported(),
			StartTime:       FormatTime(v.StartedAt),
			JobFailureCount: v.JobFailureCount.Value,
			LastJobFailure:  v.LastFailedJob.Reported(),
		}
	}
	if v := source.LegacyRestore; v.State == shared.ObjectReported {
		report.LegacyRestore = &LegacyRestore{
			Name:               v.Name.Reported(),
			UID:                v.UID.Reported(),
			RestartCompletedAt: FormatTime(v.RestartCompletedAt),
		}
	}
	return report
}
