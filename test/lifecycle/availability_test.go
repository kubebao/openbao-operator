package lifecycle_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/workload"
)

func TestAvailabilityUsesServingPool(t *testing.T) {
	yes, no := true, false
	one, two, three := int32(1), int32(2), int32(3)
	view := workload.ServingPool{
		ClusterUID: "cluster", SetOwnerUID: "cluster", SetUID: "s", SetName: "bao",
		SetGeneration: 6, SetObserved: 6, SetReplicas: 3, Replicas: 3, SetReady: 2,
		Generation: 5, Publication: 4, Desired: 1, RequestedEdit: "queued", PublishedEdit: "old", Revision: "r",
		Pods: []workload.ServingPod{
			{Name: "bao-0", UID: "a", SetUID: "s", Revision: "r", Edit: "old", Ready: &yes},
			{Name: "bao-1", UID: "b", SetUID: "s", Revision: "r", Edit: "old", Ready: &yes},
			{Name: "bao-2", UID: "replacement-pod", SetUID: "s", Revision: "r", Edit: "old", Ready: &no},
		},
	}
	check := func(observed *workload.ServingPool, report lifecycle.VoterReport, available, adoption history.Verdict) {
		t.Helper()
		got := lifecycle.CheckVoterStatus(7, observed, report)
		require.Len(t, got, 2)
		require.Equal(t, 7, got[0].Attempt)
		require.Equal(t, available, got[0].Verdict, got[0].Reason)
		require.Equal(t, adoption, got[1].Verdict, got[1].Reason)
	}
	report := lifecycle.VoterReport{Ready: &two, Available: "False", TemplateCurrent: "Unknown"}
	check(nil, report, history.Inconclusive, history.Inconclusive)
	check(&view, report, history.Pass, history.Pass)
	report.Updated = &one // An unknown publication cannot supply a count.
	check(&view, report, history.Pass, history.Fail)
	report.Updated = nil
	report.Available = "True" // Reporting against the requested single voter.
	check(&view, report, history.Fail, history.Pass)
	report.Available = "False"
	report.Updated, report.TemplateCurrent = &three, "True"
	check(&view, report, history.Pass, history.Fail)
	view.Desired = 3
	check(&view, report, history.Pass, history.Fail)
	view.Publication = 5 // A generation stamp alone cannot establish adoption.
	check(&view, report, history.Pass, history.Fail)
	view.PublishedEdit = view.RequestedEdit
	view.Revision = "updated-revision"
	view.Pods[2].Revision, view.Pods[2].Edit = view.Revision, view.PublishedEdit
	report.Updated, report.TemplateCurrent = &one, "False"
	check(&view, report, history.Pass, history.Pass)
	view.Pods[1].Ready = nil // Adoption is independent of readiness.
	check(&view, report, history.Fail, history.Pass)
	report.Ready, report.Available = nil, "Unknown"
	check(&view, report, history.Pass, history.Pass)
}

func TestServingInventoryCannotEstablishZero(t *testing.T) {
	no := false
	zero := int32(0)
	for _, tc := range []struct {
		name   string
		change func(*workload.ServingPool)
	}{
		{"old StatefulSet", func(v *workload.ServingPool) { v.SetOwnerUID = "retired-cluster" }},
		{"unobserved generation", func(v *workload.ServingPool) { v.SetGeneration++ }},
		{"wrong population", func(v *workload.ServingPool) { v.SetReplicas-- }},
		{"missing ordinal", func(v *workload.ServingPool) { v.Pods = v.Pods[:1] }},
		{"duplicate ordinal", func(v *workload.ServingPool) { v.Pods[1].Name = v.Pods[0].Name }},
		{"foreign ordinal", func(v *workload.ServingPool) { v.Pods[1].Name = "reader-1" }},
		{"duplicate identity", func(v *workload.ServingPool) { v.Pods[1].UID = v.Pods[0].UID }},
		{"other publication", func(v *workload.ServingPool) { v.Pods[0].SetUID = "retired-set" }},
		{"contradictory status", func(v *workload.ServingPool) { v.SetReady = 1 }},
		{"missing readiness", func(v *workload.ServingPool) { v.Pods[0].Ready = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := workload.ServingPool{
				ClusterUID: "c", SetOwnerUID: "c", SetUID: "s", SetName: "bao",
				Replicas: 2, SetReplicas: 2, SetGeneration: 1, SetObserved: 1,
				Pods: []workload.ServingPod{
					{Name: "bao-0", SetUID: "s", UID: "a", Ready: &no},
					{Name: "bao-1", SetUID: "s", UID: "b", Ready: &no},
				},
			}
			report := lifecycle.VoterReport{Ready: &zero, Available: "False", TemplateCurrent: "Unknown"}
			require.Equal(t, history.Pass, lifecycle.Verdict(lifecycle.CheckVoterStatus(1, &view, report)))
			tc.change(&view)
			require.Equal(t, history.Fail, lifecycle.Verdict(lifecycle.CheckVoterStatus(2, &view, report)))
			report.Available = "Unknown"
			require.Equal(t, history.Fail, lifecycle.Verdict(lifecycle.CheckVoterStatus(3, &view, report)))
			report.Ready = nil
			require.Equal(t, history.Pass, lifecycle.Verdict(lifecycle.CheckVoterStatus(4, &view, report)))
		})
	}
}
