// Package entrypoint configures startup and health checks shared by
// the controller and provisioner processes.
//
// [InitializeAdmissionTracker] checks admission dependencies before the
// manager starts. Fail mode waits for readiness. Warn mode records the
// initial result and continues. [AddManagerHealthChecks] registers
// liveness and readiness checks that also run on standby replicas.
package entrypoint
