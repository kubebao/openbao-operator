package workload

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
)

func restoreHandoffFixture(t *testing.T) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	cluster := newMinimalCluster("fresh", "recovery")
	cluster.Spec.Replicas = 1
	cluster.Annotations = map[string]string{
		constants.AnnotationRestoreOrigin: "restore", constants.AnnotationRestoreHold: "restore",
	}
	sts, err := buildStatefulSet(cluster, "isolated", false, "", "", constants.PlatformKubernetes)
	require.NoError(t, err)
	sts.UID = "retained"
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
	return cluster, sts
}

func TestRestoreHandoffFreezesBeforeConfigAndRetriesOnlyTheProjection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster, sts := restoreHandoffFixture(t)
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{}
	pod := &sts.Spec.Template.Spec
	pod.Containers = append([]corev1.Container{{Name: "sidecar", Image: "example:v1"}}, pod.Containers...)
	key := client.ObjectKeyFromObject(sts)
	const config = "resumed"
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(sts).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			live := &appsv1.StatefulSet{}
			require.NoError(t, cl.Get(ctx, key, live))
			require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, live.Spec.UpdateStrategy.Type)
			require.Equal(t, sts.Spec.Template, live.Spec.Template)
			// A concurrent edit must invalidate the second patch, even after the freeze succeeded.
			metav1.SetMetaDataAnnotation(&live.Spec.Template.ObjectMeta, "example.org/admitted", "keep")
			require.NoError(t, cl.Update(ctx, live))
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()
	m := NewManager(c, testScheme, constants.PlatformKubernetes)
	hash, err := m.PrepareRestoreHandoff(ctx, cluster, sts.UID, config)
	require.True(t, apierrors.IsConflict(err), "projection patch returned %v", err)
	require.Empty(t, hash)

	live := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(ctx, key, live))
	want := live.Spec.DeepCopy()
	access := serviceAccountProjection()
	want.Template.Spec.Volumes = append(want.Template.Spec.Volumes, access.volume)
	bao := &want.Template.Spec.Containers[1]
	bao.VolumeMounts = append(bao.VolumeMounts, access.mount)
	want.Template.Spec.EnableServiceLinks = ptr.To(true)
	want.Template.Annotations[configHashAnnotation] = computeConfigHash(config)
	hash, err = m.PrepareRestoreHandoff(ctx, cluster, sts.UID, config)
	require.NoError(t, err)
	require.Equal(t, computeConfigHash(config), hash)
	require.NoError(t, c.Get(ctx, key, live))
	require.Equal(t, want, &live.Spec)
	version := live.ResourceVersion
	_, err = m.PrepareRestoreHandoff(ctx, cluster, sts.UID, config)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, live))
	require.Equal(t, version, live.ResourceVersion)
}

func TestRestoreHandoffUsesFrozenVersionAndPreservesExistingProjection(t *testing.T) {
	t.Parallel()
	cluster, sts := restoreHandoffFixture(t)
	sts.Spec.Template.Annotations = nil
	access := serviceAccountProjection()
	// Admission has already supplied the volume, but the server still needs its mount.
	access.volume.Projected.DefaultMode = ptr.To(int32(0400))
	pod := &sts.Spec.Template.Spec
	pod.Volumes = append(pod.Volumes, access.volume)
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(sts).Build()
	m := NewManager(c, testScheme, constants.PlatformKubernetes)
	hash, err := m.PrepareRestoreHandoff(t.Context(), cluster, sts.UID, "ready")
	require.NoError(t, err)
	live := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), live))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, live.Spec.UpdateStrategy.Type)
	require.Equal(t, computeConfigHash("ready"), hash)
	require.Equal(t, hash, live.Spec.Template.Annotations[configHashAnnotation])
	require.Equal(t, pod.Volumes, live.Spec.Template.Spec.Volumes)
	require.Contains(t, live.Spec.Template.Spec.Containers[0].VolumeMounts, access.mount)
}

func TestRestoreHandoffRejectsUnboundTargetsBeforeWriting(t *testing.T) {
	t.Parallel()
	const held = "held, fresh single-voter target"
	const recorded = "recorded target StatefulSet"
	for _, tc := range []struct {
		name, reason string
		change       func(*api.OpenBaoCluster, *appsv1.StatefulSet)
	}{
		{"readers", held, func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
		}},
		{"lost hold", held, func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			delete(c.Annotations, constants.AnnotationRestoreHold)
		}},
		{"recreated", recorded, func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.UID = "replacement-target" }},
		{"another cluster owns the target", recorded, func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "other-restore-owner" }},
		{"unknown population", recorded, func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Spec.Replicas = nil }},
		{"unsafe audit mount", "auditFileStorage.mountPath", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			bao := &s.Spec.Template.Spec.Containers[0]
			bao.VolumeMounts = append(bao.VolumeMounts, corev1.VolumeMount{Name: auditFileStorageVolumeName, MountPath: "/tmp"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, sts := restoreHandoffFixture(t)
			uid := sts.UID
			tc.change(cluster, sts)
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(sts).Build()
			m := NewManager(c, testScheme, constants.PlatformKubernetes)
			hash, err := m.PrepareRestoreHandoff(t.Context(), cluster, uid, "resumed")
			var blocked *RestoreHandoffBlockedError
			require.ErrorAs(t, err, &blocked)
			require.Contains(t, blocked.Message, tc.reason)
			require.Empty(t, hash)
			saved := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), saved))
			require.Equal(t, sts.Spec, saved.Spec)
			var maps corev1.ConfigMapList
			require.NoError(t, c.List(t.Context(), &maps))
			require.Empty(t, maps.Items)
		})
	}
}
