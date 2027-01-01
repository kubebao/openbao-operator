// Package configuration renders OpenBao server configuration and repairs
// the built-in policies that the controller has permission to manage.
//
// [Render] selects the Raft peers and membership role for a workload pool
// and returns config.hcl for the workload manager to publish.
//
// [PolicyManager.Reconcile] checks each policy independently. It can repair
// policy contents but cannot grant itself approval or change JWT roles or
// auth mounts. [RequirePolicyReady] checks the policy needed to start a
// particular operation.
package configuration
