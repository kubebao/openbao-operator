package workload

import (
	"context"
	"strings"
	"testing"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRestoreHeldVoterConfig(t *testing.T) {
	const published = "published"
	for _, tt := range []struct {
		name      string
		existing  bool
		race      bool
		unowned   bool
		otherName bool
		want      string
	}{
		{name: "missing", want: published},
		{name: "existing drift is left alone", existing: true, want: "other"},
		{name: "concurrent create wins", race: true, want: "other"},
		{name: "unowned StatefulSet", unowned: true},
		{name: "template mounts another map", otherName: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newMinimalCluster("bao", "ns")
			sts, err := buildStatefulSet(cluster, published, true, "", "", "")
			require.NoError(t, err)
			if !tt.unowned {
				require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
			}
			name := resourceidentity.ConfigMapName(cluster)
			if tt.otherName {
				name += "-other"
			}
			other := workloadConfigMap(cluster, name, map[string]string{configFileName: "other"})
			require.NoError(t, resourceapply.PrepareOwned(other, cluster, testScheme))
			builder := fake.NewClientBuilder().WithScheme(testScheme)
			if tt.existing {
				builder.WithObjects(other)
			}
			if tt.race {
				builder.WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						require.NoError(t, c.Create(ctx, other))
						return c.Create(ctx, obj, opts...)
					},
				})
			}
			c := builder.Build()
			m := NewManager(c, testScheme, "")
			err = m.restoreMountedConfig(ctx, cluster, sts, name, published)
			switch {
			case tt.race:
				require.True(t, apierrors.IsAlreadyExists(err), "expected a create conflict, got %v", err)
			case tt.unowned:
				require.ErrorContains(t, err, "requires managed controller owner")
			default:
				require.NoError(t, err)
			}
			got := &corev1.ConfigMap{}
			err = c.Get(ctx, client.ObjectKeyFromObject(other), got)
			if tt.want == "" {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Data[configFileName])
		})
	}
}

func TestProjectedVoterConfigHasNoFallback(t *testing.T) {
	const accepted = "accepted"
	ctx := t.Context()
	cluster := newMinimalCluster("bao", "ns")
	name := resourceidentity.ConfigMapName(cluster)
	old, err := buildStatefulSet(cluster, "previous", true, "", "", "")
	require.NoError(t, err)
	sts, err := buildStatefulSet(cluster, accepted, true, "", "", "")
	require.NoError(t, err)
	require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
	bindConfig(old, sts, name)
	hash := computeConfigHash(accepted)
	key := configKey(hash)
	require.Contains(t, sts.Spec.Template.Spec.InitContainers[0].Env, corev1.EnvVar{Name: constants.EnvConfigSourceHash, Value: hash})
	for _, tc := range []struct {
		name string
		data map[string]string
		ok   bool
	}{
		{"correct projection", map[string]string{configFileName: "previous", key: accepted}, true},
		{"missing key", map[string]string{configFileName: accepted}, false},
		{"damaged key", map[string]string{configFileName: accepted, key: "different"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := workloadConfigMap(cluster, name, tc.data)
			require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cm).Build()
			m := NewManager(c, testScheme, "")
			content, ok, err := m.readMountedConfig(ctx, cluster, sts, name, nil)
			require.NoError(t, err)
			require.Equal(t, tc.ok, ok)
			if tc.ok {
				require.Equal(t, accepted, content)
			} else {
				require.Empty(t, content)
			}
			if !tc.ok {
				_, publishErr := m.stageConfig(ctx, cluster, sts, name, "next")
				require.ErrorContains(t, publishErr, "restore ConfigMap")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), cm))
				require.Equal(t, tc.data, cm.Data)
			}
			_, ok, err = m.readMountedConfig(ctx, cluster, sts, name, func() (string, error) { return accepted, nil })
			require.NoError(t, err)
			require.Equal(t, tc.ok, ok, "recheck a restored key on the next pass")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), cm))
			require.Equal(t, tc.data[configFileName], cm.Data[configFileName])
			if _, found := tc.data[key]; !found {
				require.Equal(t, accepted, cm.Data[key])
			} else {
				require.Equal(t, tc.data, cm.Data)
			}
			require.NoError(t, c.Delete(ctx, cm))
			require.NoError(t, m.restoreMountedConfig(ctx, cluster, sts, name, accepted))
			recovered := &corev1.ConfigMap{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), recovered))
			require.Equal(t, map[string]string{key: accepted}, recovered.Data)
		})
	}
}

func TestVoterConfigCleanupRechecksSettledGeneration(t *testing.T) {
	const current, next = "current", "next"
	cluster := newMinimalCluster("bao", "ns")
	name := resourceidentity.ConfigMapName(cluster)
	stale, err := buildStatefulSet(cluster, current, true, "", "", "")
	require.NoError(t, err)
	require.NoError(t, resourceapply.PrepareOwned(stale, cluster, testScheme))
	stale.UID = "voters"
	stale.Generation = 4
	n := *stale.Spec.Replicas
	stale.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: stale.Generation, Replicas: n, ReadyReplicas: n, CurrentReplicas: n,
		UpdatedReplicas: n, CurrentRevision: current, UpdateRevision: current,
	}
	live, err := buildStatefulSet(cluster, next, true, "", "", "")
	require.NoError(t, err)
	bindConfig(stale, live, name)
	live.UID, live.Generation, live.Status = stale.UID, stale.Generation+1, stale.Status
	data := map[string]string{configFileName: current, configKey(computeConfigHash(next)): next}
	cm := workloadConfigMap(cluster, name, data)
	require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(live, cm).Build()
	m := NewManager(c, testScheme, "")
	_, err = m.stageConfig(t.Context(), cluster, stale, name, current)
	require.ErrorContains(t, err, "changed before configuration cleanup")
	got := &corev1.ConfigMap{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cm), got))
	require.Equal(t, data, got.Data)
}

func TestOnDeleteConfigCleanupChecksLiveVoters(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	sts, err := buildStatefulSet(cluster, "accepted", true, "", "", "")
	require.NoError(t, err)
	sts.UID = "voters"
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	sts.Status = appsv1.StatefulSetStatus{
		Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3, CurrentRevision: "old", UpdateRevision: "next",
	}
	for _, tc := range []struct {
		name            string
		change          func(*corev1.Pod)
		missing, retire bool
	}{
		{name: "all replaced", retire: true},
		{name: "missing", missing: true},
		{name: "old revision", change: func(p *corev1.Pod) { p.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision }},
		{name: "foreign voter", change: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "another-set" }},
		{name: "unready", change: func(p *corev1.Pod) { p.Status.Conditions = nil }},
		{name: "terminating", change: func(p *corev1.Pod) {
			now := metav1.Now()
			p.DeletionTimestamp, p.Finalizers = &now, []string{"test.example/hold"}
		}},
		{name: "different configuration renderer", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.InitContainers, configInitContainerName).Image += "-new"
		}},
		{name: "unmounted configuration", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.InitContainers, configInitContainerName).VolumeMounts = nil
		}},
		{name: "different configuration argument", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.Containers, constants.ContainerBao).Args = []string{"server", "-config=/other/file"}
		}},
		{name: "different output directory", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.InitContainers, configInitContainerName).VolumeMounts[1].MountPath = "/other"
		}},
		{name: "unmounted rendered configuration", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.Containers, constants.ContainerBao).VolumeMounts = nil
		}},
		{name: "wrong digest", change: func(p *corev1.Pod) { delete(p.Annotations, configHashAnnotation) }},
		{name: "wrong image on updated revision", change: func(p *corev1.Pod) { p.Spec.Containers[0].Image += "-previous" }},
		{name: "different source", change: func(p *corev1.Pod) {
			volume, _ := portworkload.FindVolume(p.Spec.Volumes, configVolumeName)
			volume.ConfigMap.Name = "another-map"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{sts}
			for i := range *sts.Spec.Replicas {
				pod := newRevisionInferencePod(sts, i, true)
				pod.UID = types.UID(pod.Name)
				pod.Annotations = sts.Spec.Template.ObjectMeta.DeepCopy().Annotations
				pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
				if i == 1 && tc.missing {
					continue
				}
				if i == 1 && tc.change != nil {
					tc.change(pod)
				}
				objects = append(objects, pod)
			}
			m := NewManager(revisionInferenceTestClient(t, objects...), testScheme, "")
			retire, err := m.canRetireConfig(t.Context(), cluster, sts)
			require.NoError(t, err)
			require.Equal(t, tc.retire, retire)
		})
	}
}

func TestConfigSelectionPreservesInstalledVolumes(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	name := resourceidentity.ConfigMapName(cluster)
	render := func(content string) *appsv1.StatefulSet {
		sts, err := buildStatefulSet(cluster, content, true, "", "", "")
		require.NoError(t, err)
		return sts
	}
	const content = "installed"
	legacy := render(content)
	same := render(content)
	bindConfig(legacy, same, name)
	require.Equal(t, legacy.Spec.Template, same.Spec.Template)
	changed := render("proposal")
	bindConfig(legacy, changed, name)
	revert := render(content)
	bindConfig(changed, revert, name)
	fresh := render(content)
	bindConfig(nil, fresh, name)
	require.Equal(t, fresh.Spec.Template, revert.Spec.Template)
	key, ok := mountedConfigKey(fresh, name)
	require.True(t, ok)
	require.Equal(t, configKey(computeConfigHash(content)), key)
}

func TestCreateRetainsStagedSourcesAndChecksCapacity(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	name := resourceidentity.ConfigMapName(cluster)
	writeCount := 0
	c := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			writeCount++
			return c.Apply(ctx, obj, opts...)
		},
	}).Build()
	m := NewManager(c, testScheme, "")
	data := map[string]string{}
	for _, content := range []string{"proposed", "replacement"} {
		_, err := m.stageConfig(t.Context(), cluster, nil, name, content)
		require.NoError(t, err)
		data[configKey(computeConfigHash(content))] = content
	}
	before := writeCount
	_, err := m.stageConfig(t.Context(), cluster, nil, name, strings.Repeat("x", corev1.MaxSecretSize))
	require.True(t, apierrors.IsInvalid(err), "size error: %v", err)
	require.Equal(t, before, writeCount)
	cm := &corev1.ConfigMap{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, cm))
	require.Equal(t, data, cm.Data)
}
