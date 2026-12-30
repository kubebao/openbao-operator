//go:build integration

package integration

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// Resolve the file as kubelet would for this revision, independently of the publisher.
func voterStartupSource(t *testing.T, sts *appsv1.StatefulSet, cm *corev1.ConfigMap) string {
	t.Helper()
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name != "config" {
			continue
		}
		require.NotNil(t, v.ConfigMap)
		require.Equal(t, cm.Name, v.ConfigMap.Name)
		key := constants.OpenBaoConfigFileName
		if len(v.ConfigMap.Items) != 0 {
			require.Len(t, v.ConfigMap.Items, 1)
			require.Equal(t, key, v.ConfigMap.Items[0].Path)
			key = v.ConfigMap.Items[0].Key
		}
		source := cm.Data[key]
		require.NotEmpty(t, source, "missing startup key %q", key)
		require.Equal(t, sts.Spec.Template.Annotations[constants.AnnotationConfigHash],
			fmt.Sprintf("%x", sha256.Sum256([]byte(source))), "wrong source at %q", key)
		return source
	}
	t.Fatal("no voter config volume")
	return ""
}

func checkConfigProjection(t *testing.T, sts *appsv1.StatefulSet, cm *corev1.ConfigMap) string {
	t.Helper()
	hcl := voterStartupSource(t, sts, cm)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(hcl)))
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name == "config" {
			require.Equal(t, []corev1.KeyToPath{{Key: "config-" + hash + ".hcl", Path: constants.OpenBaoConfigFileName}}, v.ConfigMap.Items)
		}
	}
	var hashes []string
	for _, init := range sts.Spec.Template.Spec.InitContainers {
		for _, env := range init.Env {
			if env.Name == constants.EnvConfigSourceHash {
				hashes = append(hashes, env.Value)
			}
		}
	}
	require.Equal(t, []string{hash}, hashes)
	return hcl
}

func TestReaderConfigAcrossFailedPublication(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(cluster *api.OpenBaoCluster) {
		cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	})
	current := f.reportReadyReadPool(t)
	key := client.ObjectKeyFromObject(current)
	config := func() *corev1.ConfigMap {
		cm := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace,
			Name: resourceidentity.ReadReplicaConfigMapName(f.cluster)}, cm))
		return cm
	}
	initial := checkConfigProjection(t, current, config())
	require.NotContains(t, config().Data, constants.OpenBaoConfigFileName)
	require.Eventually(t, func() bool {
		redirect := current.DeepCopy()
		redirect.Spec.Template.Spec.Volumes[0].ConfigMap.Name = "another-map"
		err := f.operator.Patch(ctx, redirect, client.MergeFrom(current), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "cannot modify StatefulSet volumes")
	}, 10*time.Second, 100*time.Millisecond)
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failStatefulSetApply(t, current.Name)
	observed := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, observed))
	require.Equal(t, current.Spec.Template, observed.Spec.Template)
	require.Equal(t, initial, checkConfigProjection(t, observed, config()))
	f.reconcile(t)
	require.NoError(t, k8sClient.Get(ctx, key, observed))
	sources := config()
	require.Equal(t, initial, checkConfigProjection(t, current, sources))
	require.Contains(t, checkConfigProjection(t, observed, sources), `"debug"`)
	require.Len(t, sources.Data, 2)
	// Stale status alone must never retire a live reader's input.
	observed.Status.ObservedGeneration = observed.Generation
	observed.Status.CurrentRevision, observed.Status.UpdateRevision = "debug", "debug"
	require.NoError(t, k8sClient.Status().Update(ctx, observed))
	f.reconcile(t)
	require.Equal(t, sources.Data, config().Data)
}

func TestVoterStartupSourceAcrossTemplatePublication(t *testing.T) {
	const finalLevel = "warn"
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 3)
	require.Eventually(t, func() bool {
		redirect := f.original.DeepCopy()
		redirect.Spec.Template.Spec.Volumes[0].ConfigMap.Name = "another-map"
		err := f.operator.Patch(ctx, redirect, client.MergeFrom(f.original), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "cannot modify StatefulSet volumes")
	}, 10*time.Second, 100*time.Millisecond)
	key := client.ObjectKeyFromObject(f.cluster)
	config := func() *corev1.ConfigMap { return f.voterConfig(t) }
	original := checkConfigProjection(t, f.original, config())
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failStatefulSetApply(t, key.Name)
	held := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, held))
	require.Equal(t, f.original.Spec.Template, held.Spec.Template)
	require.Equal(t, original, voterStartupSource(t, held, config()))

	// Voter zero can be recreated from currentRevision until the last release.
	published := f.reconcile(t)
	require.Equal(t, int32(3), *published.Spec.UpdateStrategy.RollingUpdate.Partition)
	sources := config()
	require.Equal(t, original, voterStartupSource(t, f.original, sources))
	debug := voterStartupSource(t, published, sources)
	require.Contains(t, debug, `"debug"`)
	require.Len(t, sources.Data, 2)
	require.Equal(t, published.Spec.Template, f.reconcile(t).Spec.Template)
	require.Equal(t, sources.Data, config().Data, "the previous status has not observed the new template")

	for name, edit := range map[string]func(*corev1.ConfigMapVolumeSource){
		"remove selection": func(v *corev1.ConfigMapVolumeSource) { v.Items = nil },
		"another map":      func(v *corev1.ConfigMapVolumeSource) { v.Name = "another-map" },
		"another source":   func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Key = "config.hcl" },
		"another path":     func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Path = "different.hcl" },
		"optional":         func(v *corev1.ConfigMapVolumeSource) { v.Optional = ptr.To(true) },
		"file mode":        func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Mode = ptr.To(int32(0400)) },
		"volume mode":      func(v *corev1.ConfigMapVolumeSource) { v.DefaultMode = ptr.To(int32(0400)) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := published.DeepCopy()
			edit(changed.Spec.Template.Spec.Volumes[0].ConfigMap)
			require.ErrorContains(t, f.operator.Patch(ctx, changed, client.MergeFrom(published), client.DryRunAll),
				"cannot modify StatefulSet volumes")
		})
	}

	require.NoError(t, k8sClient.Get(ctx, key, published))
	published.Status.ObservedGeneration = published.Generation
	published.Status.UpdateRevision = "debug"
	published.Status.UpdatedReplicas = 0
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	f.reconcile(t)
	require.Equal(t, sources.Data, config().Data, "currentRevision still needs the old source")

	require.NoError(t, k8sClient.Get(ctx, key, published))
	reportVoterRolloutRevision(t, published, published, 0, f.cluster.Spec.Version, "debug")
	published.Status.CurrentRevision = "debug"
	published.Status.CurrentReplicas = 3
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	f.reconcile(t)
	remaining := config()
	require.Len(t, remaining.Data, 1)
	require.Equal(t, debug, voterStartupSource(t, published, remaining))
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	f.cluster.Spec.Configuration.LogLevel = finalLevel
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	next := f.reconcile(t)
	both := config()
	require.Equal(t, debug, voterStartupSource(t, published, both))
	require.Contains(t, voterStartupSource(t, next, both), fmt.Sprintf("%q", finalLevel))
}

func (f *voterScaleDownFixture) voterConfig(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	cm := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	return cm
}

func TestVoterDecrementBeforeConfigStaging(t *testing.T) {
	f := newVoterScaleDownFixture(t, 2)
	// Both sources fit separately. Together they exceed the API limit.
	cm := f.voterConfig(t)
	original := voterStartupSource(t, f.original, cm)
	original += "\n#" + strings.Repeat("x", corev1.MaxSecretSize-len(original)-2)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
	key := "config-" + hash + ".hcl"
	cm.Data = map[string]string{key: original}
	require.NoError(t, f.operator.Update(ctx, cm))
	f.original.Spec.Template.Annotations[constants.AnnotationConfigHash] = hash
	f.original.Spec.Template.Spec.Volumes[0].ConfigMap.Items[0].Key = key
	for _, c := range f.original.Spec.Template.Spec.InitContainers {
		for j := range c.Env {
			if c.Env[j].Name == constants.EnvConfigSourceHash {
				c.Env[j].Value = hash
			}
		}
	}
	require.NoError(t, f.operator.Update(ctx, f.original))
	f.original.Status.ObservedGeneration = f.original.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))

	f.cluster.Spec.Replicas = 1
	f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	// The StatefulSet controller can report the departing voter unready
	// between Raft removal and the replica write.
	f.raft.afterPrepare = func() {
		live := f.original.DeepCopy()
		live.Status.ReadyReplicas = 1
		require.NoError(t, k8sClient.Status().Update(ctx, live))
	}
	reduced := f.reconcile(t)
	require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
	require.EqualValues(t, 1, *reduced.Spec.Replicas)
	require.EqualValues(t, 1, reduced.Status.ReadyReplicas)
	require.Equal(t, "true", reduced.Annotations[constants.AnnotationMaintenance])
	require.Equal(t, f.original.Spec.Template, reduced.Spec.Template)
	require.Equal(t, f.original.Spec.UpdateStrategy, reduced.Spec.UpdateStrategy)
	require.Equal(t, cm.ResourceVersion, f.voterConfig(t).ResourceVersion)
	_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster)
	require.True(t, apierrors.IsInvalid(err), "expected ConfigMap size rejection, got %v", err)
	require.Len(t, f.raft.steps, 1)
}

func (f *voterScaleDownFixture) observeRepairHold(t *testing.T) {
	t.Helper()
	live := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.original), live))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, live.Spec.UpdateStrategy.Type)
	live.Status.ObservedGeneration = live.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, live))
}

func TestVoterRepairWaitsForPrerequisitesBeforeStaging(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	f.startVoterRepair(t)
	before := f.voterConfig(t)
	tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: f.cluster.Namespace, Name: resourceidentity.TLSServerSecretName(f.cluster),
	}}
	require.NoError(t, k8sClient.Delete(ctx, tls))
	_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster)
	require.ErrorIs(t, err, workload.ErrStatefulSetPrerequisitesMissing)
	require.Equal(t, before.ResourceVersion, f.voterConfig(t).ResourceVersion)

	f.observeRepairHold(t)
	createTLSSecret(t, f.cluster.Namespace, f.cluster.Name)
	f.cluster.Spec.Configuration.LogLevel = "trace"
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	live := f.reconcile(t)
	sources := f.voterConfig(t)
	require.Subset(t, sources.Data, before.Data)
	require.Len(t, sources.Data, len(before.Data)+1)
	require.Contains(t, voterStartupSource(t, live, sources), `"trace"`)
}

func TestVoterRepairSourceAfterFailedApply(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	f.startVoterRepair(t)
	before := f.voterConfig(t)
	require.Len(t, before.Data, 2)
	denied := apierrors.NewForbidden(appsv1.Resource("statefulsets"), f.cluster.Name, fmt.Errorf("denied"))
	f.injectStatefulSetError(t, f.cluster.Name, denied, false)
	require.Equal(t, before.Data, f.voterConfig(t).Data)

	f.observeRepairHold(t)

	// A different correction commits, but the client loses the response.
	f.cluster.Spec.Configuration.LogLevel = "trace"
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.injectStatefulSetError(t, f.cluster.Name, apierrors.NewServiceUnavailable("lost response"), true)
	live := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.original), live))
	sources := f.voterConfig(t)
	require.Len(t, sources.Data, 3)
	require.Subset(t, sources.Data, before.Data)
	require.Contains(t, voterStartupSource(t, live, sources), `"trace"`)
	require.Equal(t, live.Spec.Template, f.reconcile(t).Spec.Template)
	require.Equal(t, sources.Data, f.voterConfig(t).Data)
}

func TestOnDeleteVoterSourceRetirement(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	updateClusterStatus(t, f.cluster, func(status *api.OpenBaoClusterStatus) {
		status.Phase = api.ClusterPhaseRunning
		status.ReadyReplicas = f.cluster.Spec.Replicas
		status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
		status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue, Reason: "Ready",
			LastTransitionTime: metav1.Now()}}
	})
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
	f.cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	updateClusterStatus(t, f.cluster, func(status *api.OpenBaoClusterStatus) {
		// Match the idle transition from RollingUpdate. The empty revision
		// keeps the original name even before the first OnDelete replacement.
		status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
		status.SetServingVoters(&api.VoterPoolIdentity{ControllerRevision: f.original.Status.CurrentRevision})
		status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueControllerRevision: f.original.Status.CurrentRevision}
	})
	sts := f.reconcile(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	staged := f.voterConfig(t)
	require.Len(t, staged.Data, 2)
	accepted := voterStartupSource(t, sts, staged)

	// OnDelete leaves currentRevision behind even after every replacement.
	reportVoterRollout(t, f.original, sts, 0, scaleDownInitialVersion)
	f.reconcile(t)
	retired := f.voterConfig(t)
	require.Len(t, retired.Data, 1)
	require.Equal(t, accepted, voterStartupSource(t, sts, retired))
}
