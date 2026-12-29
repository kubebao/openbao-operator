package statusops

import (
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// observeActiveVoters uses the inventory Health already read. A StatefulSet
// can report readiness before all of its Pods appear in the cache.
func observeActiveVoters(cluster *api.OpenBaoCluster, state *StatusState) {
	voters, server := &api.VoterStatus{}, &api.OpenBaoStatus{}
	cluster.Status.Voters, cluster.Status.OpenBao = voters, server
	if cluster.Status.Initialized || cluster.Status.SelfInitialized {
		server.Initialized = ptr.To(true)
	}

	sts := state.StatefulSet
	if !observedVoterSet(cluster, sts) {
		return
	}
	voters.ReadyReplicas = ptr.To(sts.Status.ReadyReplicas)
	if !completeActivePool(cluster.Spec.Replicas, sts, state.Pods) {
		return
	}

	pods := state.Pods
	server.Version = reportedVersion(pods)
	server.SealedReplicas = countReports(pods, portopenbao.LabelSealed)
	if count := countReports(pods, portopenbao.LabelActive); count != nil && *count == 1 {
		server.ReportedLeader = state.LeaderName
	}
	if server.Initialized == nil {
		if count := countReports(pods, portopenbao.LabelInitialized); count != nil && *count == 0 {
			server.Initialized = ptr.To(false)
		}
	}
	if sts.Annotations[constants.AnnotationClusterGeneration] == strconv.FormatInt(cluster.Generation, 10) {
		voters.UpdatedReplicas = updatedVoters(sts, pods)
	}
}

func observedVoterSet(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	active := portworkload.ResolveVoterTopology(cluster).ActiveRevision
	return sts != nil && sts.DeletionTimestamp == nil && sts.UID != "" &&
		sts.Name == resourceidentity.VoterStatefulSetName(cluster, active) &&
		sts.Generation > 0 && sts.Status.ObservedGeneration == sts.Generation &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// During a scale change, a subset of voters cannot establish a uniform version,
// a unique leader or the number of sealed voters in the new pool.
func completeActivePool(desired int32, sts *appsv1.StatefulSet, pods []corev1.Pod) bool {
	if desired < 1 || ptr.Deref(sts.Spec.Replicas, 0) != desired || sts.Status.Replicas != desired || len(pods) != int(desired) {
		return false
	}
	seen := make(map[string]bool, len(pods))
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || seen[p.Name] || !resourceownership.IsStatefulSetPod(p, sts) {
			return false
		}
		seen[p.Name] = true
	}
	return true
}

func countReports(pods []corev1.Pod, label string) *int32 {
	var count int32
	for i := range pods {
		yes, known, err := portopenbao.ParseBoolLabel(pods[i].Labels, label)
		if err != nil || !known {
			return nil
		}
		if yes {
			count++
		}
	}
	return &count
}

func reportedVersion(pods []corev1.Pod) string {
	// Registration renders a build separator (+) as a hyphen, which also
	// denotes a prerelease. Do not reconstruct a version from either form.
	v := pods[0].Labels[portopenbao.LabelVersion]
	if _, err := semver.Parse(v); err != nil || strings.ContainsAny(v, "-+") {
		return ""
	}
	for i := range pods {
		if !semver.SameVersion(pods[i].Labels[portopenbao.LabelVersion], v) {
			return ""
		}
	}
	return strings.TrimPrefix(v, "v")
}

func updatedVoters(sts *appsv1.StatefulSet, pods []corev1.Pod) *int32 {
	if sts.Status.UpdateRevision == "" || portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) == "" {
		return nil
	}
	var updated int32
	for i := range pods {
		p := &pods[i]
		if p.Labels[appsv1.StatefulSetRevisionLabel] == "" {
			return nil
		}
		if portworkload.AtPublishedRevision(sts, p) {
			updated++
		}
	}
	return &updated
}

func voterTemplateCondition(status *api.VoterStatus, desired int32) metav1.Condition {
	c := metav1.Condition{Type: string(api.ConditionVoterTemplateCurrent), Status: metav1.ConditionUnknown, Reason: reasonUnknown, Message: "Waiting for the published template and all active voter Pods"}
	if status == nil || status.UpdatedReplicas == nil {
		return c
	}
	c.Status, c.Reason = metav1.ConditionFalse, "RolloutInProgress"
	if *status.UpdatedReplicas == desired {
		c.Status, c.Reason = metav1.ConditionTrue, "AllVotersUpdated"
	}
	c.Message = fmt.Sprintf("%d of %d voters use the published Pod template", *status.UpdatedReplicas, desired)
	return c
}
