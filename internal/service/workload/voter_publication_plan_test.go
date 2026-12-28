package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestPlanVoterPublication(t *testing.T) {
	const requested = "requested"
	_, original, published, _ := voterTemplateFixture(t)
	published.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(original.UID)
	published.Annotations[constants.AnnotationClusterGeneration] = "1"
	published.Annotations[constants.AnnotationResolvedMainImage] = original.Spec.Image
	published.Spec.Template.Spec.Containers[0].Image = original.Spec.Image
	*published.Spec.UpdateStrategy.RollingUpdate.Partition = 3
	published.Status.Replicas, published.Status.CurrentReplicas, published.Status.ReadyReplicas = 3, 3, 3

	for _, tt := range []struct {
		name   string
		change func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   voterPublicationAction
	}{
		{"matching deferred marker", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + requested
		}, keepVoterTemplate},
		{"rebind before accepting a match", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = requested
			s.Annotations[constants.AnnotationVoterTemplateRepair] = unpublishedVoterCorrection
		}, rebindVoterRepair},
		{"matching repair still blocks scale", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = requested
			s.Annotations[constants.AnnotationVoterTemplateRepair] = requested
			c.Spec.Replicas--
		}, waitForVoterRollout},
		{"retry before observation", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{Failure: &api.ControllerErrorStatus{}}
			s.Generation++
		}, holdVoterRetry},
		{"idle promotion", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		}, deferVoterPromotion},
		{"active upgrade before partition lock", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{}
			s.Status.UpdateRevision = s.Status.CurrentRevision
		}, waitForVoterRollout},
		{"unobserved publication", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Generation++
		}, waitForVoterRollout},
		{"settled voters", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.UpdateRevision = s.Status.CurrentRevision
		}, freezeVoterPartition},
		{"legacy upgrade before repair", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = previousVoterVersion
			delete(s.Annotations, constants.AnnotationVoterRolloutTemplate)
		}, restoreVoterMarkers},
		{"withdraw at the live count before scaling", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Spec.Replicas--
			s.Annotations[constants.AnnotationVoterTemplateVersion] = requestedVoterVersion
		}, withdrawVoterUpgrade},
		{"activate the promotion before a version change", func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = previousVoterVersion
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "published"
		}, activateDeferredVoterTemplate},
		{"in-flight correction needs live evidence", nil, repairVoterTemplate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster, sts := original.DeepCopy(), published.DeepCopy()
			if tt.change != nil {
				tt.change(cluster, sts)
			}
			desired := sts.DeepCopy()
			delete(desired.Annotations, constants.AnnotationVoterRolloutTemplate)
			before, rendered, originalCluster := sts.DeepCopy(), desired.DeepCopy(), cluster.DeepCopy()
			template := readVoterTemplate(sts)
			require.Equal(t, tt.want, template.planPublication(cluster, desired, requested, template.promotionCandidate(cluster, desired)))
			require.Equal(t, before, sts)
			require.Equal(t, rendered, desired)
			require.Equal(t, originalCluster, cluster)
		})
	}
}
