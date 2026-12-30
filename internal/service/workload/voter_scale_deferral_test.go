package workload

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const unpublishedVoterCorrection = "unpublished-correction"

func TestVoterTemplateDefersScaleOnlyWhileRepairActive(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, replicas := range []int32{1, 5} {
			t.Run(fmt.Sprintf("repair=%t/replicas=%d", active, replicas), func(t *testing.T) {
				m, cluster, sts, _ := voterTemplateFixture(t)
				sts.Status.CurrentRevision = sts.Status.UpdateRevision
				require.NoError(t, m.client.Status().Update(t.Context(), sts))
				desired := sts.DeepCopy()
				spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
				require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = desired.Annotations[constants.AnnotationVoterRolloutTemplate]
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(0))}}
				if active {
					sts.Annotations[constants.AnnotationVoterTemplateRepair] = desired.Annotations[constants.AnnotationVoterRolloutTemplate]
					sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
				}
				require.NoError(t, m.client.Update(t.Context(), sts))
				if active {
					sts.Status.CurrentRevision = "before-scale-request"
					require.NoError(t, m.client.Status().Update(t.Context(), sts))
				}
				cluster.Spec.Replicas = replicas
				cluster.Generation++
				desired = sts.DeepCopy()
				err := m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired)
				if active {
					require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending, "a matching fingerprint must not bypass repair scale deferral")
				} else {
					require.NoError(t, err, "a settled workload can accept a scale-only request")
					require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
					require.EqualValues(t, 0, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "scaling a settled workload does not lock a new template")
				}
			})
		}
	}
}

func TestMatchingVoterTemplateUsesReboundMarker(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	const fingerprint = "promoted-template"
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	sts.Annotations[constants.AnnotationVoterTemplateRepair] = unpublishedVoterCorrection
	require.NoError(t, m.client.Update(t.Context(), sts))

	desired := sts.DeepCopy()
	require.NoError(t, m.prepareVoterPublication(t.Context(), cluster, readVoterTemplate(sts), desired, fingerprint, false))
	require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Equal(t, fingerprint, desired.Annotations[constants.AnnotationVoterRolloutTemplate])
}

func TestVoterPublicationRechecksAfterRebindingRepair(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Spec.Replicas--
	cluster.Status.Upgrade = &api.UpgradeProgress{Failure: &api.ControllerErrorStatus{}}
	const fingerprint = "published"
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	sts.Annotations[constants.AnnotationVoterTemplateRepair] = unpublishedVoterCorrection
	desired := sts.DeepCopy()
	delete(desired.Annotations, constants.AnnotationVoterRolloutTemplate)

	// A pending scale prevents the matching repair from accepting the change.
	// Simulate a concurrent edit before the retry hold reads the workload again.
	live := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(sts).Build()
	reader := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if obj.GetAnnotations()[constants.AnnotationVoterTemplateRepair] == fingerprint {
				require.Equal(t, obj.GetResourceVersion(), sts.ResourceVersion, "use the result of the repair patch")
				obj.SetResourceVersion("newer")
			}
			return nil
		},
	})
	m := NewManager(live, testScheme, "").WithReader(reader)
	err := m.prepareVoterPublication(t.Context(), cluster, readVoterTemplate(sts), desired, fingerprint, false)
	require.True(t, apierrors.IsConflict(err), "expected a conflict before the retry hold, got %v", err)
	require.NotContains(t, desired.Annotations, constants.AnnotationVoterRolloutTemplate)
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterRetryHold)
}

func TestResumeFrozenVersionGrowth(t *testing.T) {
	for _, tt := range []struct {
		name      string
		mutate    func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		allow     bool
		different bool
	}{
		{name: "matching frozen version", allow: true},
		{name: "different fingerprint", different: true},
		{name: "deferred template", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "template"
		}},
		{name: "ordinary rollout", mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Spec.Version = c.Status.CurrentVersion }},
		{name: "upgrade started", mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Status.Upgrade = &api.UpgradeProgress{} }},
		{name: "later edit", mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Generation++ }},
		{name: "wrong version", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateVersion] = previousVoterVersion
		}},
		{name: "partition released", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { *s.Spec.UpdateStrategy.RollingUpdate.Partition = 4 }},
		{name: "unobserved write", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Generation++ }},
		{name: "unready voter", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Status.ReadyReplicas-- }},
		{name: "replacement started", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.CurrentReplicas--
			s.Status.UpdatedReplicas++
		}},
		{name: "repair", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{name: "retry hold", mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = "true"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Spec.Replicas = 5
			cluster.Spec.Version = "2.7.3"
			cluster.Status.CurrentVersion = "2.7.2"
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			sts.Spec.Replicas = ptr.To(int32(4))
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(5))
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 4, 4, 4
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			desired := sts.DeepCopy()
			desired.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
			fingerprint := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
			if tt.different {
				fingerprint = "different-template"
			}
			action := readVoterTemplate(sts).planPublication(cluster, desired, fingerprint, false)
			require.Equal(t, tt.allow, action == keepVoterTemplate)
		})
	}
}

func TestFrozenVersionDefersOnlyTheReadFirstRestart(t *testing.T) {
	const previousRestart = "2026-01-18T00:00:00Z"
	for _, tt := range []struct {
		name        string
		changeImage bool
		laterEdit   bool
	}{
		{name: "read pool settled"},
		{name: "different image", changeImage: true},
		{name: "later generation", laterEdit: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: testRuntimeRestartAt}
			cluster.Spec.Version = requestedVoterVersion
			sts.Status.UpdateRevision = sts.Status.CurrentRevision
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, RestartAt: ptr.To(previousRestart)}

			// Publish the version while restart ordering still holds the voters.
			published := sts.DeepCopy()
			published.Spec.Template.Spec.Containers[0].Image = "openbao/openbao:" + requestedVoterVersion
			published.Spec.Template.Annotations = map[string]string{constants.AnnotationRestartAt: previousRestart}
			require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, published))
			published.Annotations[constants.AnnotationClusterGeneration] = "1"
			published.Spec.UpdateStrategy = sts.Spec.UpdateStrategy
			published.Status.UpdateRevision = rolloutNewRevision
			published.Status.Replicas, published.Status.CurrentReplicas, published.Status.ReadyReplicas = 3, 3, 3

			desired := published.DeepCopy()
			spec.RestartAt = ptr.To(testRuntimeRestartAt)
			desired.Spec.Template.Annotations[constants.AnnotationRestartAt] = testRuntimeRestartAt
			if tt.changeImage {
				desired.Spec.Template.Spec.Containers[0].Image = "different"
			}
			if tt.laterEdit {
				cluster.Generation++
			}
			spec.preserveFrozenRestart(cluster, published, desired)
			err := m.prepareVoterTemplateRollout(t.Context(), cluster, spec, published, desired)
			if tt.laterEdit {
				require.Equal(t, testRuntimeRestartAt, desired.Spec.Template.Annotations[constants.AnnotationRestartAt])
			}
			if tt.changeImage || tt.laterEdit {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
				return
			}
			require.NoError(t, err)
			require.Equal(t, published.Spec.Template, desired.Spec.Template)
		})
	}
}
