// Package resourceapply writes Kubernetes resources after checking
// which object the operator observed and who owns it.
//
// [EnsureOwnedResourceManageable] records the live UID and resource version.
// [ApplyObserved] uses those values for an existing object. If the object
// was absent, it uses a create request to avoid overwriting an object
// created in the meantime. Read and check ownership again after a conflict.
//
// [PatchVoterRollout] checks the StatefulSet version. [ReadStatefulSetPod] and
// [DeleteVoter] distinguish the observed Pod from a replacement that
// has the same name.
package resourceapply
