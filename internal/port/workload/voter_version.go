package workload

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

// ServesRequestedVersion reports whether the installed server already has the
// requested version. A leading v selects another tag but not another version.
func ServesRequestedVersion(cluster *api.OpenBaoCluster) bool {
	return cluster.Status.CurrentVersion != "" && semver.SameVersion(cluster.Status.CurrentVersion, cluster.Spec.Version)
}

// InitialVoterVersion identifies the first published version. During
// ordered startup only the first voter may be ready. Without its report,
// require a settled set. Never infer a version from a pending revision.
func InitialVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, reported bool) string {
	if !validVoterPublication(cluster, sts) {
		return ""
	}
	if !voterTemplateSettled(sts) && (!reported || sts.Status.ObservedGeneration < sts.Generation || sts.Status.ReadyReplicas == 0 ||
		!RevisionsSettled(sts)) {
		return ""
	}
	version := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	if version == "" {
		version = cluster.Spec.Version
		if OpenBaoContainerImage(&sts.Spec.Template.Spec) != constants.GetOpenBaoImage(version) {
			return ""
		}
	}
	if _, err := semver.Parse(version); err != nil {
		return ""
	}
	return version
}

// SettledVoterVersion restores the spelling of an equivalent server version
// from the running voter publication. A desired template under a partition
// cannot establish the version of the voters it will replace.
func SettledVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, version string) string {
	if sts == nil || !voterTemplateSettled(sts) {
		return version
	}
	return publishedVoterVersion(cluster, sts, version)
}

func voterTemplateSettled(sts *appsv1.StatefulSet) bool {
	status := &sts.Status
	return status.ObservedGeneration >= sts.Generation && RevisionsSettled(sts) &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 && *sts.Spec.Replicas == status.Replicas && status.ReadyReplicas == status.Replicas
}

func validVoterPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.DeletionTimestamp != nil || sts.UID == "" ||
		sts.Name != StableVoterStatefulSetName(cluster) || sts.Namespace != cluster.Namespace ||
		!resourceownership.HasControllerOwnerReference(sts, cluster) {
		return false
	}
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	return image != "" && image == sts.Annotations[constants.AnnotationResolvedMainImage]
}

func publishedVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, version string) string {
	if version == "" || !validVoterPublication(cluster, sts) {
		return version
	}
	declared := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	if declared == "" || !semver.SameVersion(declared, version) {
		return version
	}
	return declared
}

// HasDistinctVoterRevisions reports whether Kubernetes has identified a
// template different from the one used by the current voters.
func HasDistinctVoterRevisions(sts *appsv1.StatefulSet) bool {
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Spec.Replicas != nil && sts.Status.UpdatedReplicas != *sts.Spec.Replicas
	}
	s := &sts.Status
	return s.CurrentRevision != "" && s.UpdateRevision != "" && s.CurrentRevision != s.UpdateRevision
}

// RevisionsSettled checks the controller's aggregate revision evidence.
// Callers still verify the actual Pods before authorizing a disruption.
func RevisionsSettled(sts *appsv1.StatefulSet) bool {
	return sts.Status.UpdateRevision != "" && ServingRevision(sts) == sts.Status.UpdateRevision && !HasDistinctVoterRevisions(sts)
}
