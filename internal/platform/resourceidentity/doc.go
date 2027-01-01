// Package resourceidentity derives Kubernetes resource names, labels
// and selectors for an OpenBao cluster and its workload pools.
//
// [ServicePodSelector] excludes helper Jobs that share cluster labels.
// [StatefulSetPodOrdinal] and [DataClaimOrdinal] recognize canonical names.
// Callers must check ownership separately before changing an object.
package resourceidentity
