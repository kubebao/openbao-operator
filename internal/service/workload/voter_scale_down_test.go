package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestPlanVoterScaleDown(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   voterScaleDownAction
	}{
		{name: "published ordinary rollout", want: continueVoterRollout},
		{name: "settled rollout", want: checkScaleDownSafety, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.CurrentRevision = s.Status.UpdateRevision
		}},
		{name: "frozen version", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = "2.4.3"
			s.Annotations[constants.AnnotationClusterGeneration] = "2"
			*s.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 3, 3, 3
		}},
		{name: "active upgrade", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{}
		}},
		{name: "pending version", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Version = "2.4.5"
		}},
		{name: "unobserved write", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Generation++
		}},
		{name: "future generation", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "3"
		}},
		{name: "wrong owner", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "other"
		}},
		{name: "different image", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Image = "unpublished"
		}},
		{name: "deferred", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "template"
		}},
		{name: "repair", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = "template"
		}},
		{name: "retry", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = "held"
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
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
			require.Equal(t, tt.want, planVoterScaleDown(cluster, spec, sts))
		})
	}
}
