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

func TestInterruptedVoterPublicationAtServingCount(t *testing.T) {
	// The requested shrink must wait for the frozen target to be withdrawn
	// or refreshed at three voters. Only a refresh needs a reservation.
	for _, tt := range []struct {
		name     string
		edit     func(*api.OpenBaoCluster, *appsv1.StatefulSet, *appsv1.StatefulSet)
		refresh  voterPublicationAction
		withdraw voterPublicationAction
	}{
		{"ready", nil, refreshVoterPreparation, withdrawVoterUpgrade},
		{"rendered shrink", func(c *api.OpenBaoCluster, _, d *appsv1.StatefulSet) {
			*d.Spec.Replicas = c.Spec.Replicas
		}, waitForVoterRollout, waitForVoterRollout},
		{"missing count", func(_ *api.OpenBaoCluster, _, d *appsv1.StatefulSet) {
			d.Spec.Replicas = nil
		}, waitForVoterRollout, waitForVoterRollout},
		{"unready voter", func(_ *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			s.Status.ReadyReplicas--
		}, waitForVoterRollout, waitForVoterRollout},
		{"released ordinal", func(_ *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			*s.Spec.UpdateStrategy.RollingUpdate.Partition--
		}, waitForVoterRollout, waitForVoterRollout},
		{"stale observation", func(_ *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			s.Generation++
		}, waitForVoterRollout, waitForVoterRollout},
		{"other owner", func(_ *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = otherVoterOwner
		}, waitForVoterRollout, waitForVoterRollout},
		{"lost lock", func(c *api.OpenBaoCluster, _, _ *appsv1.StatefulSet) {
			c.Status.OperationLock = nil
		}, waitForVoterRollout, withdrawVoterUpgrade},
		{"legacy publication", func(_ *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			delete(s.Annotations, constants.AnnotationVoterRolloutTemplate)
		}, restoreVoterMarkers, withdrawVoterUpgrade},
		{"unmarked current request", func(c *api.OpenBaoCluster, s, _ *appsv1.StatefulSet) {
			delete(s.Annotations, constants.AnnotationVoterRolloutTemplate)
			c.Generation--
		}, restoreVoterMarkers, waitForVoterRollout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts := frozenUpgradeFixture(t)
			cluster.Generation++
			cluster.Spec.Replicas = 1
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			desired := sts.DeepCopy()
			cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
			if tt.edit != nil {
				tt.edit(cluster, sts, desired)
			}
			if desired.Spec.Replicas != nil {
				target, err := renderedTarget(sts, desired)
				require.NoError(t, err)
				cluster.Status.SetRollingPreparation(&api.RollingPreparation{
					Attempt: "prepared", PoolUID: string(sts.UID), TargetHash: target,
					FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version,
				})
			}
			v := readVoterTemplate(sts)
			require.Equal(t, tt.refresh, v.planPublication(cluster, desired, "next", false), "refresh")
			cluster.Spec.Version = cluster.Status.CurrentVersion
			cluster.Status.SetRollingPreparation(nil)
			require.Equal(t, tt.withdraw, v.planPublication(cluster, desired, "next", false), "withdrawal")
		})
	}
}
