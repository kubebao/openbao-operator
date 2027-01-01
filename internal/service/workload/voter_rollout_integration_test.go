//go:build integration

package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestVoterTemplateRolloutRealAPI(t *testing.T) {
	environment := &envtest.Environment{}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	live, err := client.NewWithWatch(config, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	ctx, logger := t.Context(), logr.Discard()
	require.NoError(t, live.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "voter-rollout"}}))
	require.NoError(t, live.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "voter-rollout"}}))
	t.Run("adopt-installed-pool", func(t *testing.T) { testAdoptInstalledPool(t, live, "existing") })
	t.Run("adopt-joined-pool", func(t *testing.T) { testAdoptInstalledPool(t, live, "joined") })
	t.Run("adopt-reader", func(t *testing.T) { testAdoptInstalledPool(t, live, "reader") })
	t.Run("migrated-template", func(t *testing.T) { testMigratedTemplate(t, live) })
	t.Run("growth", func(t *testing.T) { testSeparateGrowth(t, live, 3) })
	t.Run("single voter growth", func(t *testing.T) { testSeparateGrowth(t, live, 1) })
	cluster := newMinimalCluster("bao", "voter-rollout")
	cluster.Spec.TLS.Enabled = false
	cluster.Generation = 1
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3}
	seedVoterClaims(t, live, cluster, spec.Name, spec.Replicas)
	m := NewManager(live, testScheme, "")
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}
	require.NoError(t, live.Get(ctx, key, sts))
	sts.Status = appsv1.StatefulSetStatus{Replicas: 3, ObservedGeneration: sts.Generation, CurrentRevision: "old", UpdateRevision: "old", ReadyReplicas: 3, UpdatedReplicas: 3}
	require.NoError(t, live.Status().Update(ctx, sts))
	cluster.Spec.Probes = &openbaov1alpha1.ProbeConfig{Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 61}}
	cluster.Generation++
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	accepted := sts.DeepCopy()
	require.NotEmpty(t, accepted.Annotations[constants.AnnotationVoterRolloutPending])
	cluster.Spec.Probes.Startup.FailureThreshold = 62
	cluster.Generation++
	require.ErrorIs(t, m.EnsureStatefulSet(ctx, logger, cluster, "changed", spec), portworkload.ErrVoterTemplateRolloutPending)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, accepted.Spec, sts.Spec)
	require.Equal(t, accepted.Generation, sts.Generation)
	// A held legacy partition must never be exposed to replacement.
	sts.Spec.UpdateStrategy = legacyPartition(3)
	require.NoError(t, live.Update(ctx, sts))
	_, err = m.AdoptVoters(ctx, cluster, sts)
	require.ErrorContains(t, err, "previous controller")
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, portworkload.VoterPartition(sts))
}

// The 0.7 API migration recreated the StatefulSets under its own field manager.
// A field that this release no longer renders must leave the template, or the
// operator never replaces a voter. Other annotations of that manager stay.
func testMigratedTemplate(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx := t.Context()
	c := newMinimalCluster("migrated", "voter-rollout")
	c.Spec.TLS.Enabled = false
	c.Generation = 2
	c.Status = openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: c.Spec.Version}
	spec := StatefulSetSpec{Name: c.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: c.Spec.Replicas}
	seedVoterClaims(t, live, c, spec.Name, spec.Replicas)
	c.Status.ControllerState = nil
	m := NewManager(live, testScheme, "")
	sts, err := buildStatefulSetForSpec(c, "fixture", true, spec, m.platform)
	require.NoError(t, err)
	require.NoError(t, preparePool(c, spec, nil, sts))
	require.NoError(t, resourceapply.PrepareOwned(sts, c, testScheme))
	retired := corev1.EnvVar{Name: "RETIRED", Value: "0.7"}
	bao := &sts.Spec.Template.Spec.Containers[0]
	bao.Env = append(bao.Env, retired)
	sts.Annotations["example.com/external"] = "kept"
	require.NoError(t, live.Create(ctx, sts, client.FieldOwner(constants.FieldOwnerAPIMigration)))
	sts.Status = appsv1.StatefulSetStatus{Replicas: 3, ObservedGeneration: sts.Generation, CurrentRevision: "old", UpdateRevision: "old", ReadyReplicas: 3, UpdatedReplicas: 3}
	require.NoError(t, live.Status().Update(ctx, sts))

	require.NoError(t, m.EnsureStatefulSet(ctx, logr.Discard(), c, "fixture", spec))
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NotContains(t, sts.Spec.Template.Spec.Containers[0].Env, retired)
	require.Equal(t, "kept", sts.Annotations["example.com/external"])
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutPending])
	_, err = m.rollOrdinary(ctx, logr.Discard(), c, sts)
	require.NoError(t, err)
}

func testSeparateGrowth(t *testing.T, live client.WithWatch, initial int32) {
	t.Helper()
	ctx := t.Context()
	name := "growth"

	target := initial + 2
	cluster := newMinimalCluster(fmt.Sprintf("%s-%d", name, initial), "voter-rollout")
	cluster.Spec.Replicas = initial
	cluster.Spec.TLS.Enabled = false
	cluster.Generation = 1
	cluster.Status.Initialized, cluster.Status.CurrentVersion = true, cluster.Spec.Version
	spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: initial}
	seedVotersWithContent(t, live, cluster, spec.Name, spec.Replicas, "", "before")
	key := client.ObjectKeyFromObject(cluster)
	check := func(count int32, source string) *appsv1.StatefulSet {
		t.Helper()
		sts := &appsv1.StatefulSet{}
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, count, *sts.Spec.Replicas)
		require.Equal(t, computeConfigHash(source), sts.Spec.Template.Annotations[configHashAnnotation])
		cm := &corev1.ConfigMap{}
		volume, found := statefulSetVolume(sts, configVolumeName)
		require.True(t, found)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: volume.ConfigMap.Name}, cm))
		require.Equal(t, source, cm.Data[volume.ConfigMap.Items[0].Key])
		return sts
	}
	err := NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logr.Discard(), cluster, "before", spec)
	require.NoError(t, err)
	before := check(initial, "before")
	before.Status = appsv1.StatefulSetStatus{ObservedGeneration: before.Generation, Replicas: initial, ReadyReplicas: initial,
		CurrentReplicas: initial, UpdatedReplicas: initial, CurrentRevision: "old", UpdateRevision: "old"}
	require.NoError(t, live.Status().Update(ctx, before))
	cluster.Spec.Replicas, spec.Replicas = target, target
	{
		cluster.Spec.Version, cluster.Spec.Image = requestedVoterVersion, "openbao/openbao:"+requestedVoterVersion
	}
	cluster.Generation++
	attempts := 0
	writer := interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				raw, err := patch.Data(obj)
				require.NoError(t, err)
				var body struct{ Spec map[string]any }
				require.NoError(t, json.Unmarshal(raw, &body))
				if _, scale := body.Spec["replicas"]; scale {
					attempts++
					require.JSONEq(t, fmt.Sprintf(`{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"replicas":%d}}`,
						before.UID, obj.GetResourceVersion(), target), string(raw))
					if attempts == 1 {
						return apierrors.NewConflict(appsv1.Resource("statefulsets"), obj.GetName(), fmt.Errorf("changed"))
					}
					require.NoError(t, c.Patch(ctx, obj, patch, opts...))
					return apierrors.NewServiceUnavailable("reply lost")
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	publish := func() error {
		return NewManager(writer, testScheme, "").WithReader(live).GrowServingVoters(ctx, logr.Discard(), cluster, before, spec, "before")
	}
	require.True(t, apierrors.IsConflict(publish()))
	check(initial, "before")
	require.True(t, apierrors.IsServiceUnavailable(publish()))
	after := check(target, "before")
	require.Equal(t, before.Spec.Template, after.Spec.Template)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, after.Spec.UpdateStrategy.Type)
	require.Equal(t, 2, attempts)
}

func createRetainedVoter(t *testing.T, live client.WithWatch, sts *appsv1.StatefulSet, i int32) {
	t.Helper()
	pod := newRevisionInferencePod(sts, i)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	pod.Annotations = sts.Spec.Template.Annotations
	// Keep the admitted initialization inputs. This test API has no service
	// account or claim controller for the pool.
	pod.Spec.ServiceAccountName, pod.Spec.DeprecatedServiceAccount = "default", ""
	for _, claim := range sts.Spec.VolumeClaimTemplates {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name + "-" + pod.Name}}})
	}
	require.NoError(t, live.Create(t.Context(), pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	require.NoError(t, live.Status().Update(t.Context(), pod))
}
