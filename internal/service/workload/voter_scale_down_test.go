package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const previousVoterVersion = "2.4.3"

func TestPlanVoterScaleDown(t *testing.T) {
	legacyVoters := func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
		delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
		*s.Spec.Replicas = 2
		s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 2, 2, 2
		s.Status.CurrentRevision = s.Status.UpdateRevision
		s.Status.UpdatedReplicas = *s.Spec.Replicas
		delete(s.Annotations, constants.AnnotationVoterRolloutPending)
	}
	for _, tt := range []struct {
		name   string
		mutate func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   voterScaleDownAction
	}{
		{name: "published ordinary rollout", want: continueVoterRollout},
		{name: "settled rollout", want: checkScaleDownSafety, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.CurrentRevision = s.Status.UpdateRevision
			s.Status.UpdatedReplicas = *s.Spec.Replicas
			delete(s.Annotations, constants.AnnotationVoterRolloutPending)
		}},
		{name: "legacy two-to-one", want: backfillVoterOwnerUID, mutate: legacyVoters},
		{name: "legacy three-to-two", want: backfillVoterOwnerUID, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			*s.Spec.Replicas = 3
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas, s.Status.UpdatedReplicas = 3, 3, 3, 3
		}},
		{name: "conflicting owner UID", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "different"
		}},
		{name: "legacy voter unavailable", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			s.Status.ReadyReplicas--
		}},
		{name: "legacy partition", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = previousVoterVersion
			s.Annotations[constants.AnnotationClusterGeneration] = "2"
			s.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas, s.Status.UpdatedReplicas = 3, 3, 3, 3
		}},
		{name: "active upgrade", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{}
		}},
		{name: "pending version", want: continueVoterRollout, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Version = "2.4.5"
		}},
		{name: "pending image", want: continueVoterRollout, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Image = "mirror.example.com/openbao/openbao:" + c.Spec.Version
		}},
		{name: "unknown version", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.CurrentVersion = ""
		}},
		{name: "version change from an earlier request", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateVersion] = requestedVoterVersion
		}},
		{name: "unobserved write", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Generation++
		}},
		{name: "future source", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "3"
		}},
		{name: "wrong owner", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "previous-cluster"
		}},
		{name: "different image", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Image = "unpublished"
		}},
		{name: "stale marker", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutPending] = "different"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Generation++
			cluster.Spec.Replicas = 1
			sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			sts.Annotations[constants.AnnotationVoterRolloutPending] = sts.Annotations[constants.AnnotationVoterRolloutTemplate]
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
			require.Equal(t, tt.want, readVoterTemplate(sts).planVoterScaleDown(cluster, spec))
		})
	}
}

func TestVoterRevisionsConverged(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.ReadyReplicas = 2
	require.True(t, VoterRevisionsConverged(cluster, sts), "readiness is a separate scale-down check")
	require.False(t, VoterRevisionsConverged(cluster, nil))
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
	}{
		{"unobserved generation", func(s *appsv1.StatefulSet) { s.Generation++ }},
		{"no revisions", func(s *appsv1.StatefulSet) { s.Status.CurrentRevision, s.Status.UpdateRevision = "", "" }},
		{"mixed revisions", func(s *appsv1.StatefulSet) { s.Status.CurrentRevision = "old" }},
		{"repair", func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{"previous owner", func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "previous-cluster" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sts.DeepCopy()
			tc.change(changed)
			require.False(t, VoterRevisionsConverged(cluster, changed))
		})
	}
}

func TestVoterReplicasDuringRetry(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.Upgrade = &api.UpgradeProgress{TargetVersion: cluster.Spec.Version}
	for _, failed := range []bool{false, true} {
		if failed {
			cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "PodNotReady"}
		}
		for _, requested := range []int32{1, 5} {
			plan := AssessVoters(cluster, sts, StatefulSetSpec{Replicas: requested})
			require.Equal(t, VoterChange{Replicas: *sts.Spec.Replicas}, plan)
		}
	}
}
