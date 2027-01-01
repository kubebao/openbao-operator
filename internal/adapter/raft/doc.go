// Package raft uses authenticated OpenBao clients to observe Raft
// membership, reconcile Autopilot and prepare changes to the voter and
// read-replica pools.
//
// [Manager.PrepareVoterStepDown] binds an election request to a specific
// Pod. The caller rechecks the planned disruption before sending it.
// [Manager.PrepareScaleDown] and [Manager.PrepareReadReplicaScaleDown]
// handle the different membership checks for removing a voter or a reader.
package raft
