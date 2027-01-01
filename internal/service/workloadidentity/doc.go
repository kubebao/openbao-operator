// Package workloadidentity determines which credentials an OpenBao
// workload or snapshot Job needs and checks their prerequisites.
//
// [EvaluateBackupReadiness] and [EvaluateRestoreReadiness] resolve the
// OpenBao login separately from access to object storage. A JWT role can
// replace a token Secret for OpenBao while the storage provider still
// requires its own credentials.
//
// [EvaluateCloudUnsealIdentity] checks the identity used to unseal the
// server. [ServiceAccountAnnotations] and [MergePodLabels] supply the
// Kubernetes metadata used by cloud identity providers.
package workloadidentity
