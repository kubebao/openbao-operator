// Package kube converts Kubernetes objects for server-side apply and
// interprets Job completion conditions.
//
// [ToApplyConfigurationWithResponse] gives callers access to the object
// that receives the API server's response. [JobTerminalCondition] lets
// callers distinguish a finished Job from one that can still run.
package kube
