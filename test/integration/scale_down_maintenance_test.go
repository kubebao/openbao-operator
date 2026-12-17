//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestScaleDownRevokesMaintenance(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	installRestoreExecutionPolicy(t)
	for _, mode := range []struct {
		name         string
		legacyReader bool
		blocked      bool
	}{
		{name: "staged"},
		{name: "blocked by restore", blocked: true},
		{name: "legacy reader", legacyReader: true},
		{name: "legacy reader blocked by restore", legacyReader: true, blocked: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, true)
			c := f.cluster
			c.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
			require.NoError(t, k8sClient.Update(ctx, c))
			voters := f.reconcile(t)
			if mode.legacyReader {
				// The Azure recreation guard can grant maintenance without
				// migrating a legacy reader's ownership annotation.
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), f.target))
				before := f.target.DeepCopy()
				delete(f.target.Annotations, constants.AnnotationOpenBaoOwnerUID)
				require.NoError(t, f.operator.Patch(ctx, f.target, client.MergeFrom(before)))
			}
			checkMaintenance := func(enabled bool) {
				t.Helper()
				checkAnnotation := func(obj client.Object) {
					t.Helper()
					if enabled {
						require.Equal(t, testTrueString, obj.GetAnnotations()[constants.AnnotationMaintenance], obj.GetName())
					} else {
						require.NotContains(t, obj.GetAnnotations(), constants.AnnotationMaintenance, obj.GetName())
					}
				}
				for _, set := range []*appsv1.StatefulSet{voters, f.target} {
					var live appsv1.StatefulSet
					require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(set), &live))
					checkAnnotation(&live)
					require.Equal(t, set.Spec.Template, live.Spec.Template)
					if mode.legacyReader && set == f.target {
						require.NotContains(t, live.Annotations, constants.AnnotationOpenBaoOwnerUID)
						require.Equal(t, set.Spec.Replicas, live.Spec.Replicas)
					}
				}
				var pods corev1.PodList
				require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(c.Namespace)))
				require.Len(t, pods.Items, 5)
				for i := range pods.Items {
					checkAnnotation(&pods.Items[i])
				}
			}
			checkMaintenance(true)
			c.Spec.Maintenance = nil
			c.Spec.Replicas = 1
			require.NoError(t, k8sClient.Update(ctx, c))
			if mode.blocked {
				f.prepareRestore(t)
			}
			f.raft.beforeChange = func() { checkMaintenance(false) }
			f.reconcile(t)
			checkMaintenance(false)
			if mode.blocked {
				require.Empty(t, f.raft.steps)
				return
			}
			f.reconcile(t)
			require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
		})
	}
}
