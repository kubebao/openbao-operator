// Package identity manages the Kubernetes identity of OpenBao Pods.
//
// [Manager.Reconcile] applies the cluster ServiceAccount, Role and
// RoleBinding. The voter and reader counts determine which Pods need
// permission to update their service registration. During scale-down,
// Pods still serving traffic can outnumber the replicas in the new spec.
package identity
