//go:build integration

package workload

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	rollingHandoffConfig = "retry_join_as_non_voter = false"
	joiningHandoffConfig = "retry_join_as_non_voter = true"
)

func seedPromotedVoterHandoff(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster, spec StatefulSetSpec) *appsv1.StatefulSet {
	t.Helper()
	held := seedSwitchedVoters(t, live, cluster, spec)
	verified, err := CheckRollingHandoff(t.Context(), live, cluster)
	require.NoError(t, err)
	require.NotNil(t, verified)
	require.Equal(t, held.UID, verified.UID)
	require.Nil(t, cluster.Status.ServingVoters())
	pool := portworkload.ServingVoterPool(&cluster.Status)
	require.Equal(t, api.VoterPoolIdentity{Revision: spec.Revision}, pool)
	cluster.Status.SetServingVoters(&pool)
	return verified
}

// A completed 0.7.1 promotion recorded only the revisioned name. The
// StatefulSet publishes rolling configuration while the Pods still run
// the joining revision. Registration has not recorded a serving pool yet.
func seedSwitchedVoters(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster, spec StatefulSetSpec) *appsv1.StatefulSet {
	t.Helper()
	ctx := t.Context()
	cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
	cluster.Status = api.OpenBaoClusterStatus{
		Initialized: true, CurrentVersion: cluster.Spec.Version, ReadyReplicas: spec.Replicas, ObservedGeneration: cluster.Generation,
		AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate,
		BlueGreen: &api.BlueGreenStatus{
			Phase: api.PhaseIdle, BlueRevision: spec.Revision, BlueImage: cluster.Spec.Image, BlueReplicas: spec.Replicas,
		},
		Conditions: []metav1.Condition{{Type: string(api.ConditionAvailable), Status: metav1.ConditionTrue, ObservedGeneration: cluster.Generation}},
	}

	// The old volume mounted config.hcl directly. The old fingerprint
	// included the locked fields from the API, before other API defaults.
	m := NewManager(live, testScheme, "")
	name := configMapNameForSpec(cluster, spec)
	require.NoError(t, m.ensureConfigMapWithName(ctx, cluster, name, rollingHandoffConfig))
	rendered, err := buildStatefulSetForSpec(cluster, rollingHandoffConfig, true, spec, "")
	require.NoError(t, err)
	set, err := m.applyStatefulSet(ctx, live, cluster, nil, rendered.DeepCopy())
	require.NoError(t, err)
	preserveLockedStatefulSetTemplateFields(rendered, set)
	fingerprint, err := portworkload.TemplateFingerprint(&rendered.Spec.Template)
	require.NoError(t, err)
	held := portworkload.WithPartition(set, spec.Replicas)
	held.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:" + fingerprint
	require.NoError(t, resourceapply.PatchVoterRollout(ctx, live, set, held))

	held.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: held.Generation, CurrentRevision: "joining", UpdateRevision: "rolling",
		Replicas: spec.Replicas, CurrentReplicas: spec.Replicas, ReadyReplicas: spec.Replicas,
	}
	require.NoError(t, live.Status().Update(ctx, held))
	running := held.DeepCopy()
	running.Spec.Template.Annotations[configHashAnnotation] = computeConfigHash(joiningHandoffConfig)
	for i := range spec.Replicas {
		createRetainedVoter(t, live, running, i)
	}
	require.True(t, portworkload.SettledVoterPromotion(cluster, held))
	key, ok := mountedConfigKey(held, name)
	require.True(t, ok)
	require.Equal(t, configFileName, key)
	return held
}

type promotedVoters struct {
	live    client.WithWatch
	cluster *api.OpenBaoCluster
	spec    StatefulSetSpec
	set     *appsv1.StatefulSet
	pods    []*corev1.Pod
}

func TestPromotedVoterHandoffWithConfigDriftRealAPI(t *testing.T) {
	environment := &envtest.Environment{}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	live, err := client.NewWithWatch(config, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	const namespace = "promoted"
	require.NoError(t, live.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
	require.NoError(t, live.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: namespace}}))
	t.Run("incomplete-handoff", func(t *testing.T) {
		testIncompleteVoterHandoff(t, live, newMinimalCluster("incomplete", namespace))
	})
	for _, tc := range []struct {
		name     string
		replicas int32
		run      func(*testing.T, *promotedVoters)
	}{
		{"pool-digest", 3, testPromotedDigestRetries},
		{"single-digest", 1, testPromotedDigestRetries},
		{"pool-restart", 3, testPromotedPoolRestart},
		{"pool-upgrade", 3, testPromotedUpgrade},
		{"single-config", 1, testPromotedConfigEdits},
		{"single-image", 1, testPromotedImageEdit},
		{"single-restart", 1, testPromotedDelayedRestart},
		{"stale-pin-after-import", 1, testPromotedStalePin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster(tc.name, namespace)
			cluster.Generation, cluster.Spec.Replicas, cluster.Spec.TLS.Enabled = 2, tc.replicas, false
			spec := StatefulSetSpec{Name: cluster.Name + "-promoted", Revision: "promoted", Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: tc.replicas}
			set := seedPromotedVoterHandoff(t, live, cluster, spec)
			v := &promotedVoters{live: live, cluster: cluster, spec: spec, set: set}
			for i := range tc.replicas {
				pod := &corev1.Pod{}
				require.NoError(t, live.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: fmt.Sprintf("%s-%d", set.Name, i)}, pod))
				v.pods = append(v.pods, pod)
			}
			// A new controller must replay the old publication without
			// activating the template or migrating the mount.
			v.publish(t, rollingHandoffConfig)
			require.Zero(t, v.reconcile(t))
			require.Equal(t, set.Generation, v.set.Generation)
			require.Equal(t, set.Spec.Template, v.set.Spec.Template)
			require.Equal(t, set.Annotations[constants.AnnotationVoterRolloutTemplate], v.set.Annotations[constants.AnnotationVoterRolloutTemplate])
			require.True(t, portworkload.SettledVoterPromotion(cluster, v.set))
			require.NotContains(t, v.set.Annotations, constants.AnnotationVoterHandoffGeneration)
			tc.run(t, v)
			for _, pod := range v.pods {
				var current corev1.Pod
				require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(pod), &current))
				require.Equal(t, pod.UID, current.UID)
				require.Nil(t, current.DeletionTimestamp)
				require.Equal(t, computeConfigHash(joiningHandoffConfig), current.Annotations[configHashAnnotation])
			}
		})
	}
}

func testIncompleteVoterHandoff(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster) {
	t.Helper()
	cluster.Generation, cluster.Spec.TLS.Enabled, cluster.Spec.Replicas = 2, false, 1
	spec := StatefulSetSpec{Name: cluster.Name + "-promoted", Revision: "promoted", Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
	held := seedSwitchedVoters(t, live, cluster, spec)
	// A repeated switch can also preserve a pin to the serving revision.
	cluster.Status.BlueGreen.BlueControllerRevision = held.Status.CurrentRevision
	_, err := CheckRollingHandoff(t.Context(), live, cluster)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"missing record", func(c *api.OpenBaoCluster) { c.Status.BlueGreen = nil }},
		{"stale controller revision", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.BlueControllerRevision = "old-revision" }},
		{"different revision", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.BlueRevision = "other" }},
		{"still upgrading", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.GreenRevision = "candidate" }},
		{"unaccepted switch", func(c *api.OpenBaoCluster) { c.Status.AcceptedUpgradeStrategy = "" }},
		{"stale availability", func(c *api.OpenBaoCluster) { c.Status.Conditions[0].ObservedGeneration-- }},
		{"missing required service", func(c *api.OpenBaoCluster) { c.Spec.Service = &api.ServiceConfig{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := cluster.DeepCopy()
			tc.change(stale)
			set, err := CheckRollingHandoff(t.Context(), live, stale)
			require.Error(t, err)
			require.Nil(t, set)
			require.Nil(t, stale.Status.ServingVoters())
		})
	}
	// A full partition alone does not identify a deferred publication.
	before := held.DeepCopy()
	delete(held.Annotations, constants.AnnotationVoterRolloutTemplate)
	require.NoError(t, resourceapply.PatchVoterRollout(t.Context(), live, before, held))
	got, err := CheckRollingHandoff(t.Context(), live, cluster)
	require.ErrorContains(t, err, "partition")
	require.Nil(t, got)
}

func testPromotedStalePin(t *testing.T, v *promotedVoters) {
	t.Helper()
	// A stale pin in both records must not turn a deferred template into
	// an ordinary single-voter rollout during an otherwise identical retry.
	v.cluster.Status.BlueGreen.BlueControllerRevision = "old-revision"
	v.cluster.Status.ServingVoters().ControllerRevision = v.cluster.Status.BlueGreen.BlueControllerRevision
	original := v.set
	v.publish(t, rollingHandoffConfig)
	v.reconcile(t)
	require.EqualValues(t, 1, portworkload.VoterPartition(v.set))
	require.Equal(t, original.Generation, v.set.Generation)
	require.Equal(t, original.Annotations[constants.AnnotationVoterRolloutTemplate], v.set.Annotations[constants.AnnotationVoterRolloutTemplate])
}

func (v *promotedVoters) reload(t *testing.T) {
	t.Helper()
	var set appsv1.StatefulSet
	require.NoError(t, v.live.Get(t.Context(), client.ObjectKeyFromObject(v.set), &set))
	require.Equal(t, v.set.UID, set.UID)
	v.set = &set
}

func (v *promotedVoters) publish(t *testing.T, content string) {
	t.Helper()
	m := NewManager(v.live, testScheme, "")
	require.NoError(t, m.EnsureStatefulSet(t.Context(), logr.Discard(), v.cluster, content, v.spec))
	v.reload(t)
}

func (v *promotedVoters) observe(t *testing.T, revision string) {
	t.Helper()
	v.set.Status.ObservedGeneration = v.set.Generation
	v.set.Status.UpdateRevision = revision
	require.NoError(t, v.live.Status().Update(t.Context(), v.set))
}

func (v *promotedVoters) reconcile(t *testing.T) time.Duration {
	t.Helper()
	m := NewManager(v.live, testScheme, "")
	result, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), v.cluster)
	require.NoError(t, err)
	v.reload(t)
	return result.RequeueAfter
}

func (v *promotedVoters) setPodReady(t *testing.T, ordinal int, ready corev1.ConditionStatus) {
	t.Helper()
	pod := v.pods[ordinal]
	pod.Status.Conditions[0].Status = ready
	require.NoError(t, v.live.Status().Update(t.Context(), pod))
}

func testPromotedDigestRetries(t *testing.T, v *promotedVoters) {
	t.Helper()
	server := "openbao/openbao@sha256:" + computeConfigHash("server")
	init := "example.org/init@sha256:" + computeConfigHash("init")
	// An interrupted apply must leave the previous template and its hold intact.
	original := v.set
	v.spec.InitContainerImage = init
	blocked := NewManager(blockVoterPublication(v.live), testScheme, "").WithReader(v.live)
	err := blocked.EnsureStatefulSet(t.Context(), logr.Discard(), v.cluster, rollingHandoffConfig, v.spec)
	require.True(t, apierrors.IsServiceUnavailable(err), "interrupted publication: %v", err)
	v.reload(t)
	require.Equal(t, original.Generation, v.set.Generation)
	require.True(t, portworkload.SettledVoterPromotion(v.cluster, v.set))

	for _, resolution := range []struct{ revision, server, init string }{
		{"init-only", "", init},
		{"both", server, init},
		{"server-only", server, ""},
		{"rolling", "", ""},
	} {
		v.spec.Image, v.spec.InitContainerImage = resolution.server, resolution.init
		v.publish(t, rollingHandoffConfig)
		v.observe(t, resolution.revision)
		v.publish(t, rollingHandoffConfig)
		require.Zero(t, v.reconcile(t))
		require.True(t, portworkload.SettledVoterPromotion(v.cluster, v.set))
		require.Equal(t, getContainerImage(v.cluster, resolution.server), v.set.Annotations[constants.AnnotationResolvedMainImage])
		wantInit := resolution.init
		if wantInit == "" {
			wantInit = v.cluster.Spec.InitContainer.Image
		}
		require.Equal(t, wantInit, portworkload.ConfigInitContainerImage(&v.set.Spec.Template.Spec))
		require.Equal(t, v.cluster.Spec.Image, portworkload.PromotedVoterImage(v.set))
		if resolution.server == "" {
			require.NotContains(t, v.set.Annotations, constants.AnnotationVoterPreviousImage)
		}
	}
}

func testPromotedPoolRestart(t *testing.T, v *promotedVoters) {
	t.Helper()
	v.spec.Image = "openbao/openbao@sha256:" + computeConfigHash("resolved")
	v.publish(t, rollingHandoffConfig)
	v.observe(t, "resolved")
	require.Equal(t, v.cluster.Spec.Image, v.set.Annotations[constants.AnnotationVoterPreviousImage])
	v.cluster.Generation++
	v.cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-19T15:00:00Z"}
	v.spec.RestartAt = &v.cluster.Spec.Runtime.RestartAt
	blocked := func() {
		t.Helper()
		m := NewManager(v.live, testScheme, "")
		require.ErrorIs(t, m.EnsureStatefulSet(t.Context(), logr.Discard(), v.cluster, rollingHandoffConfig, v.spec), portworkload.ErrVoterTemplateRolloutPending)
		v.reload(t)
		require.True(t, portworkload.DeferredVoterPromotion(v.cluster, v.set))
		require.Empty(t, v.set.Spec.Template.Annotations[constants.AnnotationRestartAt])
	}
	target := v.pods[2]
	target.Spec.Containers[0].Image = "other.example.org/openbao:unknown"
	require.NoError(t, v.live.Update(t.Context(), target))
	blocked()
	target.Spec.Containers[0].Image = v.cluster.Spec.Image
	require.NoError(t, v.live.Update(t.Context(), target))

	// One unavailable target can need repair. A second unready Pod
	// blocks publication even if the StatefulSet reports only one.
	v.setPodReady(t, 2, corev1.ConditionFalse)
	v.set.Status.ReadyReplicas = 2
	require.NoError(t, v.live.Status().Update(t.Context(), v.set))
	v.setPodReady(t, 0, corev1.ConditionFalse)
	blocked()
	v.setPodReady(t, 0, corev1.ConditionTrue)
	v.publish(t, rollingHandoffConfig)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, v.set.Spec.UpdateStrategy.Type)
	require.NotEmpty(t, v.set.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Equal(t, *v.spec.RestartAt, v.set.Spec.Template.Annotations[constants.AnnotationRestartAt])
	require.NotContains(t, v.set.Annotations, constants.AnnotationVoterPreviousImage)
	v.observe(t, "repair")
	require.Positive(t, v.reconcile(t), "staging a repair cannot replace a voter without fresh Raft observations")
}

func testPromotedUpgrade(t *testing.T, v *promotedVoters) {
	t.Helper()
	v.cluster.Generation++
	v.cluster.Spec.Version = requestedVoterVersion
	v.cluster.Spec.Image = "openbao/openbao:" + requestedVoterVersion
	// Finish the already published configuration before an upgrade can
	// replace it. The upgrade image cannot become a repair target.
	m := NewManager(v.live, testScheme, "")
	require.ErrorIs(t, m.EnsureStatefulSet(t.Context(), logr.Discard(), v.cluster, "upgrade", v.spec), portworkload.ErrVoterTemplateRolloutPending)
	v.reload(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, v.set.Spec.UpdateStrategy.Type)
	require.Equal(t, v.cluster.Status.CurrentVersion, v.set.Annotations[constants.AnnotationVoterTemplateVersion])
	require.Equal(t, v.pods[0].Spec.Containers[0].Image, portworkload.OpenBaoContainerImage(&v.set.Spec.Template.Spec))
	require.Equal(t, computeConfigHash(rollingHandoffConfig), v.set.Spec.Template.Annotations[configHashAnnotation])
	require.NotEmpty(t, v.set.Annotations[constants.AnnotationVoterTemplateRepair])
	v.observe(t, "rolling")
	require.Positive(t, v.reconcile(t))
}

func testPromotedConfigEdits(t *testing.T, v *promotedVoters) {
	t.Helper()
	// A second request can arrive before observation. A third can
	// supersede the observed template before the partition opens.
	for _, content := range []string{"first", "second", "correction"} {
		before := v.set.Annotations[constants.AnnotationVoterRolloutTemplate]
		v.cluster.Generation++
		v.publish(t, content)
		latest := v.set.Annotations[constants.AnnotationVoterRolloutTemplate]
		require.True(t, portworkload.ValidVoterFingerprint(latest))
		require.NotEqual(t, before, latest)
		require.Equal(t, computeConfigHash(content), v.set.Spec.Template.Annotations[configHashAnnotation])
		require.Less(t, v.set.Status.ObservedGeneration, v.set.Generation)
		require.EqualValues(t, 1, portworkload.VoterPartition(v.set))
		if content == "second" {
			v.observe(t, content)
		}
	}
	v.releaseSingle(t, "correction", false)
}

func testPromotedImageEdit(t *testing.T, v *promotedVoters) {
	t.Helper()
	v.spec.Image = "openbao/openbao@sha256:" + computeConfigHash("original")
	v.publish(t, rollingHandoffConfig)
	v.observe(t, "resolved")
	require.Zero(t, v.reconcile(t))
	require.True(t, portworkload.SettledVoterPromotion(v.cluster, v.set))

	// Verification can fall back to the requested tag and recover before
	// Kubernetes observes the publication. Keep the original Pod image.
	v.cluster.Generation++
	v.cluster.Spec.Image = "mirror.example.org/openbao:" + v.cluster.Spec.Version
	digest := "mirror.example.org/openbao@sha256:" + computeConfigHash("verified")
	var markers [3]string
	for i, image := range []string{digest, "", digest} {
		v.spec.Image = image
		v.publish(t, rollingHandoffConfig)
		require.True(t, portworkload.SingleVoterRolloutHeld(v.cluster, v.set))
		require.Equal(t, getContainerImage(v.cluster, image), v.set.Annotations[constants.AnnotationResolvedMainImage])
		require.Equal(t, v.pods[0].Spec.Containers[0].Image, v.set.Annotations[constants.AnnotationVoterPreviousImage])
		markers[i] = v.set.Annotations[constants.AnnotationVoterRolloutTemplate]
	}
	require.NotEqual(t, markers[0], markers[1])
	require.Equal(t, markers[0], markers[2])
	v.observe(t, "verified")
	pod := v.pods[0]
	original := pod.Spec.Containers[0].Image
	pod.Spec.Containers[0].Image = "another.example.org/openbao:unexpected"
	require.NoError(t, v.live.Update(t.Context(), pod))
	v.reconcile(t)
	require.EqualValues(t, 1, portworkload.VoterPartition(v.set))
	pod.Spec.Containers[0].Image = original
	require.NoError(t, v.live.Update(t.Context(), pod))
	v.cluster.Generation++
	v.publish(t, "image-and-config")
	v.releaseSingle(t, "image-and-config", true)
}

func testPromotedDelayedRestart(t *testing.T, v *promotedVoters) {
	t.Helper()
	// Reader ordering can publish the generation before the voter restart.
	v.cluster.Generation++
	v.cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-19T15:00:00Z"}
	v.spec.RestartAt = new(string)
	v.publish(t, rollingHandoffConfig)
	require.Equal(t, fmt.Sprint(v.cluster.Generation), v.set.Annotations[constants.AnnotationClusterGeneration])
	require.True(t, portworkload.SettledVoterPromotion(v.cluster, v.set))
	v.spec.RestartAt = &v.cluster.Spec.Runtime.RestartAt
	v.spec.Image = "openbao/openbao@sha256:" + computeConfigHash("restart")
	v.publish(t, rollingHandoffConfig)
	v.releaseSingle(t, rollingHandoffConfig, true)
	require.Equal(t, *v.spec.RestartAt, v.set.Spec.Template.Annotations[constants.AnnotationRestartAt])
}

func (v *promotedVoters) releaseSingle(t *testing.T, content string, ready bool) {
	t.Helper()
	require.Less(t, v.set.Status.ObservedGeneration, v.set.Generation)
	v.reconcile(t)
	require.True(t, portworkload.SingleVoterRolloutHeld(v.cluster, v.set))
	v.observe(t, "latest")
	// The Pod and the StatefulSet counters must agree before release.
	v.setPodReady(t, 0, corev1.ConditionFalse)
	v.reconcile(t)
	require.EqualValues(t, 1, portworkload.VoterPartition(v.set))
	if ready {
		v.setPodReady(t, 0, corev1.ConditionTrue)
	} else {
		v.set.Status.ReadyReplicas = 0
		require.NoError(t, v.live.Status().Update(t.Context(), v.set))
	}
	v.publish(t, content)
	v.reconcile(t)
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, v.set.Spec.UpdateStrategy.Type)
	require.Zero(t, portworkload.VoterPartition(v.set))
	require.NotContains(t, v.set.Annotations, constants.AnnotationVoterPreviousImage)
	require.NotContains(t, v.set.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
}
