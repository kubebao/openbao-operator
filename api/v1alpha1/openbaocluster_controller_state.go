package v1alpha1

// ClusterControllerState contains the information needed to resume work
// after an interruption. Only the operator interprets these fields.
type ClusterControllerState struct {
	// RolledBackRevision prevents another attempt at the discarded Green
	// target until the request changes or an administrator requests a retry.
	// +kubebuilder:validation:Pattern="^[a-f0-9]{16}$"
	// +optional
	RolledBackRevision string `json:"rolledBackRevision,omitempty"`
	// Backup identifies the Job reserved by the current backup owner.
	// +optional
	Backup *BackupOperationState `json:"backup,omitempty"`
}

// BackupOperationState distinguishes a reservation from a Job whose
// creation may have succeeded without a response from the API server.
type BackupOperationState struct {
	// JobName is the exact name in the cluster namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	JobName string `json:"jobName"`
	// Submitting prevents a second submission until the operator
	// observes the owned Job or confirms that creation failed.
	// +optional
	Submitting bool `json:"submitting,omitempty"`
}

// SameReservation compares the owner and acquisition of two observations.
// The same owner can update the message and renew the lock without taking
// a new reservation. Two absent locks also match.
func (lock *OperationLockStatus) SameReservation(other *OperationLockStatus) bool {
	if lock == nil || other == nil {
		return lock == other
	}
	return lock.Operation == other.Operation && lock.Holder == other.Holder &&
		lock.RequestUID == other.RequestUID && lock.AcquiredAt.Equal(other.AcquiredAt)
}
