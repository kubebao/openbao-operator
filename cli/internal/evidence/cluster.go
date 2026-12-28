// Package evidence defines CLI display models and a normalized shared capture.
// Command envelopes own process results; shared analysis consumes only the capture.
package evidence

import (
	"time"

	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// Snapshot describes a bounded collection attempt, not an atomic cluster snapshot.
type Snapshot struct {
	NormalizedEvidence *diagnose.Capture `json:"normalizedEvidence,omitempty"`
	SchemaVersion      string            `json:"schemaVersion"`
	ResultCode         string            `json:"resultCode"`
	StartedAt          time.Time         `json:"startedAt"`
	CompletedAt        time.Time         `json:"completedAt"`
	Target             Target            `json:"target"`
	Observation        *Observation      `json:"observation"`
	Collection         []Step            `json:"collection"`
	Related            *Related          `json:"related,omitempty"`
}

// Cluster returns the single cluster retained for analysis, or nil.
func (s Snapshot) Cluster() *shared.Cluster {
	if s.NormalizedEvidence == nil || len(s.NormalizedEvidence.Clusters) != 1 {
		return nil
	}
	return s.NormalizedEvidence.Clusters[0].Observation
}

type Target struct {
	// Selection retains the invocation details needed for suggested commands.
	// Captures and JSON never carry local kubeconfig paths or executable arguments.
	Selection         *Selection `json:"-"`
	DeclaredTarget    string     `json:"declaredTarget,omitempty"`
	Context           string     `json:"context"`
	KubernetesCluster string     `json:"kubernetesCluster"`
	Namespace         string     `json:"namespace"`
	Name              string     `json:"name"`
	APIGroup          string     `json:"apiGroup,omitempty"`
	APIVersion        string     `json:"apiVersion,omitempty"`
	UID               string     `json:"uid,omitempty"`
}

type Selection struct {
	Entry   string
	Target  string
	Merged  bool
	Context string
}

type Step struct {
	Generation      *int64    `json:"generation,omitempty"`
	Resource        string    `json:"resource,omitempty"`
	Namespace       string    `json:"namespace,omitempty"`
	Name            string    `json:"name,omitempty"`
	APIGroup        string    `json:"apiGroup"`
	Action          string    `json:"action"`
	Outcome         string    `json:"outcome"`
	CollectedAt     time.Time `json:"collectedAt"`
	UID             string    `json:"uid,omitempty"`
	ResourceVersion string    `json:"resourceVersion,omitempty"`
}

// Attention maps selected shared rule findings and incomplete coverage for status.
type Attention struct {
	Code string `json:"code"`
	// Severity is info, warning, or error for rule findings, and empty for incomplete evaluation.
	Severity string `json:"severity,omitempty"`
	Summary  string `json:"summary"`
	Field    string `json:"field"`
}
