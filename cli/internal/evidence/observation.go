package evidence

import (
	"errors"
	"time"

	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// Observation is the shared list and status view. Cluster supplies detail for
// text output only. Ordinary JSON never includes the diagnostic capture.
type Observation struct {
	Cluster              *shared.Cluster        `json:"-"`
	CollectedAt          time.Time              `json:"collectedAt"`
	ResourceVersion      string                 `json:"resourceVersion"`
	Generation           *int64                 `json:"generation"`
	ObservedGeneration   *int64                 `json:"observedGeneration"`
	Acknowledgement      shared.GenerationState `json:"acknowledgement"`
	Available            shared.ConditionStatus `json:"available"`
	VoterTemplateCurrent shared.ConditionStatus `json:"voterTemplateCurrent"`
	RequestedVersion     string                 `json:"requestedVersion"`
	InstalledVersion     string                 `json:"installedVersion"`
	Voters               Voters                 `json:"voters"`
	ReadReplicas         shared.ReplicaCounts   `json:"readReplicas"`
	Paused               *bool                  `json:"paused"`
	MaintenanceEnabled   *bool                  `json:"maintenanceEnabled"`
	ActiveUpgrade        *shared.UpgradeRecord  `json:"activeUpgrade,omitempty"`
	LastUpgrade          *shared.UpgradeRecord  `json:"lastUpgrade,omitempty"`
	ConsecutiveFailures  shared.Integer         `json:"consecutiveFailures"`
	LastBackup           *time.Time             `json:"lastBackup,omitempty"`
	RestoreTest          *RestoreTestSummary    `json:"restoreTest,omitempty"`
	Attention            []Attention            `json:"attention"`
	Missing              []diagnose.RuleID      `json:"missing"`
}

// Voters retains absent, invalid, implied and reported counts separately.
type Voters struct {
	Desired shared.Integer       `json:"desired"`
	Ready   shared.Integer       `json:"ready"`
	Active  *shared.ActiveVoters `json:"active,omitempty"`
}

type Attention struct {
	Rule     diagnose.RuleID   `json:"rule"`
	Severity diagnose.Severity `json:"severity"`
	Summary  string            `json:"summary"`
}

// Inspect returns a field path instead of retaining a rejected observation.
func Inspect(c *shared.Cluster, at time.Time) (*Observation, string) {
	if c == nil {
		return nil, "cluster"
	}
	s, err := diagnose.Inspect(*c, at)
	if err != nil {
		var invalid *shared.ValidationError
		if errors.As(err, &invalid) && invalid.Path != "" {
			return nil, invalid.Path
		}
		return nil, "cluster"
	}
	o := &Observation{
		Cluster:              c,
		CollectedAt:          *c.Reference.CollectedAt.Value,
		ResourceVersion:      c.Reference.ResourceVersion.Reported(),
		Generation:           c.Generation.Value,
		ObservedGeneration:   c.ObservedGeneration.Value,
		Acknowledgement:      c.Acknowledgement(),
		Available:            s.Available,
		VoterTemplateCurrent: s.VoterTemplateCurrent,
		RequestedVersion:     c.DesiredVersion.Reported(),
		InstalledVersion:     c.ObservedVersion.Reported(),
		Voters:               Voters{Desired: c.DesiredReplicas, Ready: c.ReadyReplicas, Active: c.Voters},
		ReadReplicas:         c.ReadReplicas,
		Paused:               c.Paused.Value,
		MaintenanceEnabled:   c.Maintenance.Enabled.Value,
		ActiveUpgrade:        c.ActiveUpgrade,
		LastUpgrade:          c.LastUpgrade,
		LastBackup:           c.Backup.LastSuccessAt.Value,
		ConsecutiveFailures:  c.Backup.ConsecutiveFailures,
		RestoreTest:          SummarizeRestoreTest(c.Backup),
		Attention:            Summarize(s.Findings),
		Missing:              append([]diagnose.RuleID{}, s.Missing...),
	}
	return o, ""
}

// Summarize omits the diagnostic input and its repeated resource identities.
func Summarize(findings []diagnose.Finding) []Attention {
	a := make([]Attention, len(findings))
	for i, f := range findings {
		a[i] = Attention{Rule: f.Rule, Severity: f.Severity, Summary: f.Summary}
	}
	return a
}

// FormatTime returns the reported instant in UTC, or "" when none was reported.
func FormatTime(value shared.Timestamp) string {
	if value.Value == nil {
		return ""
	}
	return value.Value.UTC().Format(time.RFC3339Nano)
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
