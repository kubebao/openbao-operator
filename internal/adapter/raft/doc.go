// Package raft uses authenticated OpenBao clients to observe Raft
// membership, reconcile Autopilot and remove peers during scale-down.
//
// [Manager.PrepareVoterStepDown] binds an election request to a specific
// Pod. The caller rechecks the planned disruption before sending it.
// [Manager.RemoveVoterForScaleDown] can also update Autopilot or request
// a leader step-down. [Manager.RemoveReadReplicaForScaleDown] removes
// only non-voters. The caller changes the StatefulSet replica count.
package raft
