// Package openbao defines the OpenBao API contracts and the rules for
// interpreting server and Raft observations.
//
// [ClientFactory] builds [ClusterActions] for a target. Policy changes and
// leader handoff use separate capabilities, [PolicyClient] and
// [LeaderRuntime]. The HTTP implementation lives in internal/adapter/openbao.
//
// [RaftMembershipReader] supplies membership and Autopilot observations.
// [CheckVoterDisruption] checks the voters that would remain after a
// replacement. Read replicas cannot contribute to a voting majority.
package openbao
