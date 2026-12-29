package v1alpha1

// ClusterControllerState contains the information needed to resume work
// after an interruption. Only the operator interprets these fields.
type ClusterControllerState struct {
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
