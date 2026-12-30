// Package backup correlates observed snapshot results with their producing Jobs.
package backup

// Execution identifies the installation, the snapshot request and the actual
// Job incarnation. A deterministic Job name cannot establish this binding.
type Execution struct {
	ClusterUID string
	ID         string
	JobUID     string
}

// Job records the request bound to an execution independently of its result.
type Job struct {
	Execution
	PreUpgrade bool
	// ResetRequest records the pending request at worker creation. The
	// request can change while the worker is running on the same attempt.
	ResetRequest string
	From         string
	Target       string
	Transition   string
	AttemptID    string
	// These bindings describe the request at submission. A later read of
	// the current voter pool or target cannot supply them retroactively.
	PoolUID    string `json:",omitempty"`
	TargetHash string `json:",omitempty"`
}

// Receipt reports a terminal result. A successful Job condition alone does
// not identify the captured artifact.
type Receipt struct {
	Execution
	Succeeded bool
	CaptureID string
}

// Observations holds Lifecycle deliveries, indexed by event number.
type Observations struct {
	Jobs     map[int]Job
	Receipts map[int]Receipt
}

// Origin requires a Job read since the submitting process started. Older
// bindings can contradict the new one but cannot supply a missing read.
func (o Observations) Origin(r Receipt, since int) (int, string) {
	if r.ClusterUID == "" || r.ID == "" || r.JobUID == "" {
		return 0, "missing snapshot execution identity"
	}
	if !r.Succeeded || r.CaptureID == "" {
		return 0, "no successful snapshot receipt"
	}
	var origin int
	var binding Job
	for id, job := range o.Jobs {
		if job.JobUID != r.JobUID && (job.ClusterUID != r.ClusterUID || job.ID != r.ID) {
			continue
		}
		if job.Execution != r.Execution || (binding != (Job{}) && binding != job) {
			return 0, "conflicting snapshot execution or Job UID"
		}
		binding = job
		if id >= since && (origin == 0 || id < origin) {
			origin = id
		}
	}
	if origin == 0 {
		return 0, "missing snapshot Job binding"
	}
	for _, other := range o.Receipts {
		if other != r && (other.JobUID == r.JobUID || other.CaptureID == r.CaptureID) {
			return origin, "conflicting results for the Job or capture"
		}
	}
	return origin, ""
}
