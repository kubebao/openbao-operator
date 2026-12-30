package statusops

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// Keep service registration and readiness independent of a later request.
// Only template adoption needs a publication for that request.
func observeActiveVoters(cluster *api.OpenBaoCluster, state *StatusState) {
	voters, server := &api.VoterStatus{ReadyReplicas: state.ReadyReplicas}, &api.OpenBaoStatus{}
	cluster.Status.Voters, cluster.Status.OpenBao = voters, server
	if state.PublishedReplicas > 0 {
		voters.PublishedReplicas = ptr.To(state.PublishedReplicas)
	}
	if cluster.Status.Initialized || cluster.Status.SelfInitialized {
		server.Initialized = ptr.To(true)
	}

	pods := state.Pods
	if len(pods) == 0 {
		return
	}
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
	if state.PublishedForRequest(cluster) {
		voters.UpdatedReplicas = state.UpdatedReplicas()
	}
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

func voterTemplateCondition(cluster *api.OpenBaoCluster, state *StatusState) metav1.Condition {
	status, published := cluster.Status.Voters, state.PublishedReplicas
	c := metav1.Condition{
		Type: string(api.ConditionVoterTemplateCurrent), Status: metav1.ConditionUnknown, Reason: reasonUnknown,
		Message: "Waiting for the published template and all active voter Pods",
	}
	if status == nil || status.UpdatedReplicas == nil || published < 1 {
		return c
	}
	c.Status, c.Reason = metav1.ConditionFalse, ReasonRolloutInProgress
	c.Message = fmt.Sprintf("%d of %d voters use the published Pod template", *status.UpdatedReplicas, published)
	if *status.UpdatedReplicas == published {
		c.Status, c.Reason = metav1.ConditionTrue, ReasonAllVotersUpdated
	} else if state.RetainsPriorRevision(cluster) {
		c.Reason = ReasonVoterTemplateRetained
		c.Message += ". The operator retains the earlier revision until a separate rollout"
	}
	return c
}
