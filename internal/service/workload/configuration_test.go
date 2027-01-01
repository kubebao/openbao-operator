package workload

import (
	"context"
	"slices"
	"strings"
	"testing"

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
	"github.com/kubebao/openbao-operator/internal/port/initmanager"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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
		want mountedConfigState
	}{
		{"correct projection", map[string]string{configFileName: "previous", key: accepted}, mountVerified},
		{"missing key", map[string]string{configFileName: accepted}, mountMissing},
		{"damaged key", map[string]string{configFileName: accepted, key: "different"}, mountUnusable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := workloadConfigMap(cluster, name, tc.data)
			require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cm).Build()
			m := NewManager(c, testScheme, "")
			content, state, err := readMountedConfig(ctx, m.reader, cluster, sts, name)
			require.NoError(t, err)
			require.Equal(t, tc.want, state)
			if tc.want == mountVerified {
				require.Equal(t, accepted, content)
			} else {
				require.Empty(t, content)
				_, publishErr := m.stageConfig(ctx, cluster, sts, name, "next")
				require.ErrorContains(t, publishErr, "restore ConfigMap")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), cm))
				require.Equal(t, tc.data, cm.Data)
			}
			rendered := false
			render := func() (string, error) {
				rendered = true
				return accepted, nil
			}
			_, ok, err := m.ensureMountedConfig(ctx, cluster, sts, name, render)
			require.NoError(t, err)
			require.Equal(t, tc.want == mountMissing, rendered, "render only a missing projection")
			require.Equal(t, tc.want == mountVerified, ok, "recheck a restored key on the next pass")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), cm))
			require.Equal(t, tc.data[configFileName], cm.Data[configFileName])
			if tc.want == mountMissing {
				require.Equal(t, accepted, cm.Data[key])
				content, state, err = readMountedConfig(ctx, m.reader, cluster, sts, name)
				require.NoError(t, err)
				require.Equal(t, mountVerified, state)
				require.Equal(t, accepted, content)
			} else {
				require.Equal(t, tc.data, cm.Data)
			}
			require.NoError(t, c.Delete(ctx, cm))
			_, ok, err = m.ensureMountedConfig(ctx, cluster, sts, name, render)
			require.NoError(t, err)
			require.False(t, ok, "recheck a recreated ConfigMap on the next pass")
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

func TestSettledConfigCleanupChecksLiveVoters(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	sts, err := buildStatefulSet(cluster, "accepted", true, "", "", "")
	require.NoError(t, err)
	sts.UID = "voters"
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	sts.Status = appsv1.StatefulSetStatus{
		Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3, CurrentReplicas: 3, CurrentRevision: "next", UpdateRevision: "next",
	}
	for _, tc := range []struct {
		name            string
		change          func(*corev1.Pod)
		missing, retire bool
	}{
		{name: "all replaced", retire: true},
		{name: "missing", missing: true},
		{name: "old revision", change: func(p *corev1.Pod) { p.Labels[appsv1.StatefulSetRevisionLabel] = "previous-config" }},
		{name: "foreign voter", change: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "another-set" }},
		{name: "unready", change: func(p *corev1.Pod) { p.Status.Conditions = nil }},
		{name: "terminating", change: func(p *corev1.Pod) {
			now := metav1.Now()
			p.DeletionTimestamp, p.Finalizers = &now, []string{"test.example/hold"}
		}},
		{name: "different configuration renderer", change: func(p *corev1.Pod) {
			portworkload.FindContainer(p.Spec.InitContainers, configInitContainerName).Image += "-new"
		}},
		{name: "source hash added to an unprojected renderer", change: func(p *corev1.Pod) {
			renderer := portworkload.FindContainer(p.Spec.InitContainers, configInitContainerName)
			renderer.Env = append(renderer.Env, corev1.EnvVar{Name: constants.EnvConfigSourceHash, Value: "unexpected-input"})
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
				pod := newRevisionInferencePod(sts, i)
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
			retire, err := m.canRetireConfig(t.Context(), sts)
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

func publishedRendererPod(t *testing.T) (*appsv1.StatefulSet, *corev1.Pod) {
	t.Helper()
	c := newMinimalCluster("bao", "ns")
	c.Spec.SelfInit = &api.SelfInitConfig{Enabled: true}
	sts, err := buildStatefulSet(c, "published", false, "", "", "")
	require.NoError(t, err)
	bindConfig(nil, sts, resourceidentity.ConfigMapName(c))
	addSelfInitSecretInputs(&sts.Spec.Template.Spec, []initmanager.SecretInput{{SecretName: "bootstrap", SecretKey: "input", FileName: "input"}})
	sts.Status.UpdateRevision = "current"
	pod := newRevisionInferencePod(sts, 0)
	pod.Annotations = sts.Spec.Template.ObjectMeta.DeepCopy().Annotations
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	require.True(t, portworkload.ReadyWithPublishedConfig(sts, pod))
	return sts, pod
}

func TestPublishedRendererEnvironment(t *testing.T) {
	sts, pod := publishedRendererPod(t)
	renderer := portworkload.FindContainer(pod.Spec.InitContainers, configInitContainerName)
	require.NotNil(t, renderer)
	require.NotNil(t, findEnvVar(renderer.Env, constants.EnvConfigSourceHash))
	for _, name := range []string{constants.EnvHostname, constants.EnvPodIP} {
		v := findEnvVar(renderer.Env, name)
		require.NotNil(t, v)
		require.NotNil(t, v.ValueFrom)
		require.NotNil(t, v.ValueFrom.FieldRef)
		v.ValueFrom.FieldRef.APIVersion = "v1"
	}
	renderer.Env = append(renderer.Env, corev1.EnvVar{Name: "INJECTED", Value: "unrelated"})
	slices.Reverse(renderer.Env)
	renderer.VolumeMounts = append(renderer.VolumeMounts, corev1.VolumeMount{Name: "injected", MountPath: "/extra"})
	before := sts.DeepCopy()
	require.True(t, portworkload.ReadyWithPublishedConfig(sts, pod))
	require.Equal(t, before, sts, "comparison must not default the stored template")
	for _, tc := range []struct {
		name   string
		change func(*corev1.Container)
	}{
		{"wrong hostname field", func(c *corev1.Container) {
			findEnvVar(c.Env, constants.EnvHostname).ValueFrom.FieldRef.FieldPath = "metadata.namespace"
		}},
		{"wrong Pod IP field", func(c *corev1.Container) {
			findEnvVar(c.Env, constants.EnvPodIP).ValueFrom.FieldRef.FieldPath = "status.hostIP"
		}},
		{"wrong field API version", func(c *corev1.Container) {
			findEnvVar(c.Env, constants.EnvHostname).ValueFrom.FieldRef.APIVersion = "v2"
		}},
		{"literal Pod IP", func(c *corev1.Container) {
			*findEnvVar(c.Env, constants.EnvPodIP) = corev1.EnvVar{Name: constants.EnvPodIP, Value: "127.0.0.1"}
		}},
		{"missing hostname", func(c *corev1.Container) {
			c.Env = slices.DeleteFunc(c.Env, func(v corev1.EnvVar) bool { return v.Name == constants.EnvHostname })
		}},
		{"missing hash", func(c *corev1.Container) {
			c.Env = slices.DeleteFunc(c.Env, func(v corev1.EnvVar) bool { return v.Name == constants.EnvConfigSourceHash })
		}},
		{"different hash", func(c *corev1.Container) {
			findEnvVar(c.Env, constants.EnvConfigSourceHash).Value = computeConfigHash("another configuration")
		}},
		{"hash from a field", func(c *corev1.Container) {
			*findEnvVar(c.Env, constants.EnvConfigSourceHash) = fieldEnv(constants.EnvConfigSourceHash, "metadata.name")
		}},
		{"earlier conflicting hash", func(c *corev1.Container) {
			c.Env = append([]corev1.EnvVar{{Name: constants.EnvConfigSourceHash, Value: "unexpected-input"}}, c.Env...)
		}},
		{"later conflicting hostname", func(c *corev1.Container) {
			c.Env = append(c.Env, corev1.EnvVar{Name: constants.EnvHostname, Value: "unexpected-input"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := pod.DeepCopy()
			tc.change(portworkload.FindContainer(changed.Spec.InitContainers, configInitContainerName))
			require.False(t, portworkload.ReadyWithPublishedConfig(sts, changed))
		})
	}
}

func TestPublishedRendererConflictingDuplicates(t *testing.T) {
	sts, pod := publishedRendererPod(t)
	want := portworkload.FindContainer(sts.Spec.Template.Spec.InitContainers, configInitContainerName)
	got := portworkload.FindContainer(pod.Spec.InitContainers, configInitContainerName)
	duplicate := fieldEnv(constants.EnvPodIP, "status.podIP")
	duplicate.ValueFrom.FieldRef.APIVersion = "v1"
	got.Env = append(got.Env, duplicate)
	require.True(t, portworkload.ReadyWithPublishedConfig(sts, pod), "both declarations resolve to the Pod IP")
	conflict := fieldEnv(constants.EnvPodIP, "status.hostIP")
	want.Env = append(want.Env, conflict)
	require.False(t, portworkload.ReadyWithPublishedConfig(sts, pod))
	got.Env[len(got.Env)-1] = conflict
	require.False(t, portworkload.ReadyWithPublishedConfig(sts, pod), "matching conflicts are still ambiguous")
}

func TestPublishedRendererFiles(t *testing.T) {
	sts, pod := publishedRendererPod(t)
	for _, tc := range []struct {
		name   string
		change func(*corev1.PodSpec)
	}{
		{"bootstrap projection", func(spec *corev1.PodSpec) {
			v, _ := portworkload.FindVolume(spec.Volumes, selfInitInputsVolumeName)
			v.Projected.Sources[0].Secret.Name = "different-bootstrap-secret"
		}},
		{"bootstrap path", func(spec *corev1.PodSpec) {
			mount, _ := getVolumeMount(portworkload.FindContainer(spec.InitContainers, configInitContainerName).VolumeMounts, selfInitInputsVolumeName)
			mount.MountPath = "/elsewhere"
		}},
		{"wrapper output", func(spec *corev1.PodSpec) {
			mount, _ := getVolumeMount(portworkload.FindContainer(spec.InitContainers, configInitContainerName).VolumeMounts, utilsVolumeName)
			mount.MountPath = "/elsewhere"
		}},
		{"wrapper input", func(spec *corev1.PodSpec) {
			mount, _ := getVolumeMount(portworkload.FindContainer(spec.Containers, constants.ContainerBao).VolumeMounts, utilsVolumeName)
			mount.Name = "unrelated-volume"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := pod.DeepCopy()
			tc.change(&changed.Spec)
			require.False(t, portworkload.ReadyWithPublishedConfig(sts, changed))
		})
	}
}
