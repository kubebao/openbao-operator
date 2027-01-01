// Package statuspatch writes a merge patch to the Kubernetes status
// subresource. [PatchMerge] uses the caller's original object as the base.
// Keep that copy unchanged while preparing the new status.
package statuspatch
