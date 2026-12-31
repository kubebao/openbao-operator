package workload

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestVoterReplacementOwnership(t *testing.T) {
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	for _, tt := range []struct {
		name         string
		change       func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		resizeYields bool
		scaleDown    voterScaleDownAction
		observeRaft  bool
	}{
		{
			name: "ordinary rollout before a new version request",
			change: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
				c.Spec.Version = requestedVoterVersion
			},
			resizeYields: true, scaleDown: verifyCurrentVoterImage, observeRaft: true,
		},
		{
			name: "published version from an older generation",
			change: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				s.Annotations[constants.AnnotationVoterTemplateVersion] = requestedVoterVersion
			},
			resizeYields: true, scaleDown: waitForVoterPublication,
		},
		{
			name: "frozen upgrade before the first release",
			change: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				c.Status.CurrentVersion = previousVoterVersion
				s.Annotations[constants.AnnotationClusterGeneration] = "2"
				*s.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			},
			resizeYields: true, scaleDown: waitForVoterPublication,
		},
		{
			name: "template held by the 0.7 controller",
			change: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				marker := s.Annotations[constants.AnnotationVoterRolloutTemplate]
				s.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:" + marker
				*s.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			},
			resizeYields: true, scaleDown: continueVoterRollout, observeRaft: true,
		},
		{
			name: "missing marker with mixed revisions",
			change: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				delete(s.Annotations, constants.AnnotationVoterRolloutTemplate)
			},
			resizeYields: true, scaleDown: waitForVoterPublication,
		},
		{
			name: "published repair",
			change: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				s.Spec.UpdateStrategy = onDelete
				s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
			},
			resizeYields: true, scaleDown: continueVoterRollout, observeRaft: true,
		},
		{
			name: "retry hold after revisions converge",
			change: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				c.Status.Upgrade = &api.UpgradeProgress{Failure: &api.ControllerErrorStatus{Reason: "PodNotReady"}}
				s.Spec.UpdateStrategy = onDelete
				s.Status.CurrentRevision = s.Status.UpdateRevision
				s.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			},
			resizeYields: true, scaleDown: waitForVoterPublication,
		},
		{
			name: "hold a retired strategy",
			change: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
				c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
				s.Spec.UpdateStrategy = onDelete
			},
			resizeYields: true, scaleDown: waitForVoterPublication,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Generation, cluster.Spec.Replicas = 2, 1
			sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
			updated := &corev1.Pod{}
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: "bao-2"}, updated))
			updated.Spec.Containers[0].Image = cluster.Spec.Image
			require.NoError(t, m.client.Update(t.Context(), updated))
			tt.change(cluster, sts)
			status := sts.Status
			require.NoError(t, m.client.Update(t.Context(), sts))
			sts.Status = status
			require.NoError(t, m.client.Status().Update(t.Context(), sts))

			require.Equal(t, tt.resizeYields, VoterRolloutOwnsReplacements(cluster, sts))
			require.Equal(t, tt.scaleDown, readVoterTemplate(sts).planVoterScaleDown(cluster, StatefulSetSpec{Replicas: 1}))
			// Only the workload owner starts a fresh Raft observation on the first pass.
			_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			live := &appsv1.StatefulSet{}
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), live))
			require.Equal(t, tt.observeRaft, live.Annotations[constants.AnnotationVoterRolloutObservation] != "")
			require.Equal(t, sts.Spec, live.Spec)
		})
	}
}
