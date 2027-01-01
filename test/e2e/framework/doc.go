//go:build e2e

// Package framework manages the tenant lifecycle for an end-to-end test.
//
// [New] uses the supplied client to create a restricted namespace and
// an OpenBaoTenant, then waits for provisioning. [NewSetup] also creates
// the client. [Framework.Cleanup] removes the test namespace and tenant.
package framework
