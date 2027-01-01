package v1alpha1

import "slices"

// ClusterControllerState contains the information needed to resume work
// after an interruption. Only the operator interprets these fields.
type ClusterControllerState struct {
	// ServingVoters retains the serving pool across operations and strategy changes.
	// +optional
	ServingVoters *VoterPoolIdentity `json:"servingVoters,omitempty"`
	// Installation records the commitments needed to repair lost resources.
	// +optional
	Installation *InstallationState `json:"installation,omitempty"`
	// Rolling records the accepted workload and any pending recovery point.
	// +optional
	Rolling *RollingPreparation `json:"rolling,omitempty"`
	// Backup identifies the Job reserved by the current backup owner.
	// +optional
	Backup *BackupOperationState `json:"backup,omitempty"`
}

// VoterPoolIdentity selects the pool that serves client traffic. A strategy
// change does not rename the pool.
type VoterPoolIdentity struct {
	// Revision is the suffix of the serving StatefulSet name. An empty
	// suffix selects the original StatefulSet named after the cluster.
	Revision string `json:"revision"`
}

// ServingVoters returns the routing decision, or nil before adoption.
func (s *OpenBaoClusterStatus) ServingVoters() *VoterPoolIdentity {
	if s.ControllerState == nil {
		return nil
	}
	return s.ControllerState.ServingVoters
}

// SetServingVoters records the pool independently of upgrade progress.
func (s *OpenBaoClusterStatus) SetServingVoters(pool *VoterPoolIdentity) {
	if s.ControllerState == nil {
		if pool == nil {
			return
		}
		s.ControllerState = &ClusterControllerState{}
	}
	s.ControllerState.ServingVoters = pool
}

// RollingPreparation binds a workload to its recovery point before publication.
// It also records a snapshot requested before the first voter replacement
// when the operator has already published the new template.
type RollingPreparation struct {
	// Attempt identifies this acceptance across retries of the status write.
	Attempt string `json:"attempt"`
	// FromVersion identifies the serving version at acceptance.
	FromVersion string `json:"fromVersion"`
	// TargetVersion identifies the proposed OpenBao version.
	TargetVersion string `json:"targetVersion"`
	// PoolUID identifies the StatefulSet that must still serve the voters.
	PoolUID string `json:"poolUID"`
	// SourceHash identifies the serving voter template and population before publication.
	// +optional
	SourceHash string `json:"sourceHash,omitempty"`
	// Fence identifies the last invalidation of pending voter writes.
	// +optional
	Fence string `json:"fence,omitempty"`
	// TransitionHash binds the recovery point to the version transition.
	// It excludes voter resource requests, limits and placement.
	// +optional
	TransitionHash string `json:"transitionHash,omitempty"`
	// TargetHash identifies the exact proposed voter template and population.
	TargetHash string `json:"targetHash"`
	// SnapshotJob reserves the required recovery point before submission.
	// +optional
	SnapshotJob string `json:"snapshotJob,omitempty"`
	// SnapshotPolicy identifies the requested backup inputs without the
	// schedule or retention of periodic backups.
	// +optional
	SnapshotPolicy string `json:"snapshotPolicy,omitempty"`
	// SnapshotUID binds observations to one instance of the reserved Job.
	// +optional
	SnapshotUID string `json:"snapshotUID,omitempty"`
	// SnapshotRetry identifies the retry request in effect when the operator
	// reserved this Job. A failed Job needs a different request to try again.
	// +optional
	SnapshotRetry string `json:"snapshotRetry,omitempty"`
	// SnapshotStopping prevents a cancelled Job from authorizing the rollout
	// even if the request changes back before the worker exits.
	// +optional
	SnapshotStopping bool `json:"snapshotStopping,omitempty"`
	// SnapshotComplete records success independently of Job retention.
	// +optional
	SnapshotComplete bool `json:"snapshotComplete,omitempty"`
}

// RollingPreparation returns the pre-publication commitment, if any.
func (s *OpenBaoClusterStatus) RollingPreparation() *RollingPreparation {
	if s.ControllerState == nil {
		return nil
	}
	return s.ControllerState.Rolling
}

// SetRollingPreparation replaces only the rolling owner's commitment.
func (s *OpenBaoClusterStatus) SetRollingPreparation(p *RollingPreparation) {
	if s.ControllerState == nil {
		if p == nil {
			return
		}
		s.ControllerState = &ClusterControllerState{}
	}
	s.ControllerState.Rolling = p
}

// InstallationState binds repair to what the operator previously established.
// A request alone cannot establish that a replacement is safe.
type InstallationState struct {
	// Voters identifies the last settled voter pool.
	// +optional
	Voters *InstalledPool `json:"voters,omitempty"`
	// Readers identifies the last settled read replica pool.
	// +optional
	Readers *InstalledPool `json:"readers,omitempty"`

	// NetworkGrants identifies the accepted routes in both ordinary network
	// policies. A repair can restore a route only if it is still authorized.
	// +kubebuilder:validation:MaxItems=1024
	// +kubebuilder:validation:items:Pattern="^v1:[a-f0-9]{64}$"
	// +listType=atomic
	// +optional
	NetworkGrants []string `json:"networkGrants,omitempty"`
}

// InstalledPool records the source of a verified recovery decision. The
// operator replaces it only after the new publication has converged.
type InstalledPool struct {
	// StatefulSetUID identifies the observed StatefulSet incarnation.
	// +kubebuilder:validation:MinLength=1
	StatefulSetUID string `json:"statefulSetUID"`
	// Generation is the observed StatefulSet generation.
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`
	// RequestGeneration identifies the adopted cluster request.
	// +kubebuilder:validation:Minimum=1
	RequestGeneration int64 `json:"requestGeneration"`
	// RecoveryID binds the resolved images and retained storage to the
	// cluster request that the pool has adopted.
	// +kubebuilder:validation:Pattern="^v1:[a-f0-9]{64}$"
	RecoveryID string `json:"recoveryID"`

	// Joined records that the installed voters joined an existing cluster
	// without the bootstrap configuration. Recovery must preserve that choice.
	// +optional
	Joined bool `json:"joined,omitempty"`
}

// Installation returns the last recorded installation, if known.
func (s *OpenBaoClusterStatus) Installation() *InstallationState {
	if s.ControllerState == nil {
		return nil
	}
	return s.ControllerState.Installation
}

// InstalledNetworkGrants returns a copy of the established route identities.
func (s *OpenBaoClusterStatus) InstalledNetworkGrants() []string {
	if installed := s.Installation(); installed != nil {
		return slices.Clone(installed.NetworkGrants)
	}
	return nil
}

// SetInstalledNetworkGrants records the routes observed after policy publication.
func (s *OpenBaoClusterStatus) SetInstalledNetworkGrants(grants []string) {
	s.EnsureInstallation().NetworkGrants = slices.Clone(grants)
}

// EnsureInstallation returns the operator's writable installation state.
func (s *OpenBaoClusterStatus) EnsureInstallation() *InstallationState {
	if s.ControllerState == nil {
		s.ControllerState = &ClusterControllerState{}
	}
	if s.ControllerState.Installation == nil {
		s.ControllerState.Installation = &InstallationState{}
	}
	return s.ControllerState.Installation
}

// BackupOperationState distinguishes a reservation from a Job whose
// creation may have succeeded without a response from the API server.
type BackupOperationState struct {
	// JobName is the exact name in the cluster namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	JobName string `json:"jobName"`
	// Submitting prevents a second submission until the operator observes the
	// owned Job, confirms that creation failed, or stops waiting for the Job.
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
