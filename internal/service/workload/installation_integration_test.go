//go:build integration

package workload

import (
	"context"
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

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"k8s.io/utils/ptr"
)

// Start with an owned publication from a previous controller. Only the live
// objects survive. No controller checkpoint or initial Pod state is assumed.
func testAdoptInstalledPool(t *testing.T, live client.WithWatch, pool string) {
	t.Helper()
	ctx := t.Context()
	c := newMinimalCluster(pool, "voter-rollout")
	joined := pool == "joined"
	c.Generation = 3
	c.Spec.TLS.Enabled = false
	c.Status = api.OpenBaoClusterStatus{Initialized: true, CurrentVersion: c.Spec.Version}
	spec := StatefulSetSpec{Name: c.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: c.Spec.Replicas}
	if joined {
		c.Spec.SelfInit = &api.SelfInitConfig{Enabled: true}
		c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
		c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
		c.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: "green", Phase: api.PhaseIdle}
		spec.Revision = "green"
		spec.Name = c.Name + "-green"
	}
	if pool == "reader" {
		c.Spec.SelfInit = &api.SelfInitConfig{Enabled: true}
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: spec.Replicas}
		spec.Pool = constants.LabelValueOpenBaoWorkloadPoolReadReplica
		spec.Name = resourceidentity.ReadReplicaStatefulSetName(c)
		spec.DisableSelfInit = true
	}
	seedVoterClaims(t, live, c, spec.Name, spec.Replicas)
	c.Status.ControllerState = nil
	m := NewManager(live, testScheme, "")
	const content = "original inputs"
	created := spec
	created.DisableSelfInit = spec.DisableSelfInit || joined
	template, err := buildStatefulSetForSpec(c, content, true, created, m.platform)
	require.NoError(t, err)
	require.NoError(t, preparePool(c, spec, nil, template))
	require.NoError(t, m.ensureConfigMapWithName(ctx, c, configMapNameForSpec(c, spec), content))
	sts, err := m.applyStatefulSet(ctx, live, c, nil, template)
	require.NoError(t, err)
	reconcile := func() error { return m.EnsureStatefulSet(ctx, logr.Discard(), c, content, spec) }
	require.NoError(t, reconcile())
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3, UpdatedReplicas: 3, CurrentRevision: "adopt", UpdateRevision: "adopt"}
	require.NoError(t, live.Status().Update(ctx, sts))
	for i := range 2 {
		createRetainedVoter(t, live, sts, int32(i))
	}
	require.NoError(t, reconcile())
	require.Nil(t, c.Status.Installation(), "one Pod is missing despite ready counters")
	createRetainedVoter(t, live, sts, 2)
	require.NoError(t, reconcile())
	require.NotNil(t, c.Status.Installation())
	proof := installedPool(c, spec.Pool)
	require.NotNil(t, proof)
	require.Equal(t, string(sts.UID), proof.StatefulSetUID)
	require.NotEmpty(t, proof.RecoveryID)
	require.Equal(t, joined, proof.Joined)
	same := &appsv1.StatefulSet{}
	key := client.ObjectKeyFromObject(sts)
	require.NoError(t, live.Get(ctx, key, same))
	require.Equal(t, sts.UID, same.UID)
	require.Equal(t, sts.Generation, same.Generation)
	require.Equal(t, sts.Spec.Template, same.Spec.Template)

	// The API preserves locked Pod fields on updates. A change to the request
	// cannot grant permission to apply those fields on retained volumes.
	originalSecurity := c.Spec.SecurityContext
	group := int64(4000)
	c.Generation++
	c.Spec.SecurityContext = &corev1.PodSecurityContext{FSGroup: &group}
	require.NoError(t, reconcile())
	require.Equal(t, proof, installedPool(c, spec.Pool))
	c.Spec.SecurityContext = originalSecurity
	c.Generation++
	// Keep an orphan as a separate sign that recovery cannot proceed yet.
	require.NoError(t, live.Delete(ctx, same))
	require.ErrorIs(t, reconcile(), ErrStatefulSetPrerequisitesMissing)
	for i := range 3 {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", spec.Name, i), Namespace: c.Namespace}}
		require.NoError(t, live.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	}
	image := c.Spec.Image
	c.Spec.Image = "other.invalid/openbao:" + c.Spec.Version
	require.ErrorIs(t, reconcile(), ErrStatefulSetPrerequisitesMissing)
	c.Spec.Image = image
	require.ErrorIs(t, m.EnsureStatefulSet(ctx, logr.Discard(), c, "new operator default", spec), ErrStatefulSetPrerequisitesMissing)
	changed := spec
	at := "2026-02-01T22:00:00Z"
	changed.RestartAt = &at
	require.ErrorIs(t, m.EnsureStatefulSet(ctx, logr.Discard(), c, content, changed), ErrStatefulSetPrerequisitesMissing)
	// Another workload pass can replace a checkpoint after this one has
	// staged the ConfigMap. A stale pass must still leave the claims alone.
	reads := 0
	m.WithTopologyReader(func(_ context.Context, observed *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
		live := observed.DeepCopy()
		reads++
		if reads > 1 {
			live.Status.ControllerState.Installation = nil
		}
		return live, nil
	})
	require.ErrorIs(t, reconcile(), ErrStatefulSetPrerequisitesMissing)
	require.Equal(t, 2, reads)
	m.WithTopologyReader(nil)
	require.NoError(t, reconcile())
	recovered := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, recovered))
	require.NotEqual(t, sts.UID, recovered.UID)
	require.Equal(t, sts.Spec.Template, recovered.Spec.Template)
}

func testGreenTemplate(t *testing.T, live client.WithWatch) {
	ctx := t.Context()
	c := newMinimalCluster("existinggreen", "voter-rollout")
	c.Spec.Replicas = 3
	c.Spec.TLS.Enabled = false
	c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	c.Status = api.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.7.2", BlueGreen: &api.BlueGreenStatus{BlueRevision: "blue", GreenRevision: "green", GreenReplicas: 3, Phase: api.PhaseDeployingGreen}}
	m := NewManager(live, testScheme, "")
	const content, image, initImage = "server inputs", "openbao/openbao:2.7.4", "registry.invalid:5000/openbao-init:latest"
	spec := revisionSpec(c, image, initImage, "green", true)
	require.NoError(t, live.Create(ctx, &corev1.Secret{ObjectMeta: staticKeyFixture{cluster: c}.owned(c.Name + "-unseal-key")}))
	require.NoError(t, m.EnsureStatefulSetWithRevision(ctx, logr.Discard(), c, content, image, initImage, "green", true))
	set := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: spec.Name}
	require.NoError(t, live.Get(ctx, key, set))
	check := func(s *appsv1.StatefulSet) error { return m.CheckGreenTemplate(ctx, c, s, content, image, initImage) }
	require.NoError(t, check(set))
	require.NotEmpty(t, set.Spec.Template.Spec.InitContainers)
	edit := set.DeepCopy()
	edit.Spec.Template.Spec.InitContainers[0].Image = "new.invalid/init:latest"
	require.Error(t, check(edit))
	edit = set.DeepCopy()
	edit.Spec.Template.Spec.InitContainers[0].ImagePullPolicy = corev1.PullNever
	require.Error(t, check(edit))
	edit = set.DeepCopy()
	edit.Spec.Template.Spec.Containers = append(edit.Spec.Template.Spec.Containers, corev1.Container{Name: "unexpected"})
	require.Error(t, check(edit))
	c.Status.BlueGreen.Commitment = &api.BlueGreenCommitment{TargetHash: "accepted", GreenUID: set.UID}
	fingerprint, err := portworkload.TemplateFingerprint(&set.Spec.Template)
	require.NoError(t, err)
	c.Status.BlueGreen.Commitment.GreenTemplateHash = fingerprint
	c.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(14))}
	require.NoError(t, m.CheckGreenTemplate(ctx, c, set, "", image, initImage), "a later request cannot change what was adopted")
	require.Error(t, check(edit))
	c.Spec.SecurityContext = nil
	cfg := &corev1.ConfigMap{}
	key.Name = configMapNameForSpec(c, spec)
	require.NoError(t, live.Get(ctx, key, cfg))
	name, ok := mountedConfigKey(set, key.Name)
	require.True(t, ok)
	cfg.Data[name] = "unaccepted"
	require.NoError(t, live.Update(ctx, cfg))
	require.Error(t, check(set))
	version := cfg.ResourceVersion
	require.NoError(t, live.Get(ctx, key, cfg))
	require.Equal(t, version, cfg.ResourceVersion, "verification must not rewrite a mounted configuration")

	// This API server hosts only built-in resources. Intercept the cluster
	// read to model an authorization change before repairing a missing key.
	require.NoError(t, live.Delete(ctx, cfg))
	b := c.Status.BlueGreen
	b.OperationID = "upgrade"
	b.Phase = api.PhaseSyncing
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
	current := c.DeepCopy()
	m.WithReader(interceptor.NewClient(live, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if req, ok := obj.(*api.OpenBaoCluster); ok {
			current.DeepCopyInto(req)
			return nil
		}
		return cl.Get(ctx, k, obj, opts...)
	}}))
	for _, change := range []func(*api.BlueGreenStatus){
		func(bg *api.BlueGreenStatus) { bg.OperationID = "replacement" },
		func(bg *api.BlueGreenStatus) { bg.Commitment.GreenTemplateHash = "" },
		func(bg *api.BlueGreenStatus) { bg.Commitment.GreenUID = "" },
		func(bg *api.BlueGreenStatus) { bg.Phase = api.PhaseIdle },
	} {
		current = c.DeepCopy()
		change(current.Status.BlueGreen)
		require.Error(t, check(set))
		require.True(t, apierrors.IsNotFound(live.Get(ctx, key, cfg)), "a changed operation must not repair Green")
	}
	current = c.DeepCopy()
	stale := set.DeepCopy()
	stale.ResourceVersion = "1"
	require.Error(t, check(stale))
	require.True(t, apierrors.IsNotFound(live.Get(ctx, key, cfg)))
	require.Error(t, check(set), "wait for an independent read after restoring the input")
	cfg = &corev1.ConfigMap{}
	require.NoError(t, live.Get(ctx, key, cfg))
	require.Equal(t, content, cfg.Data[name])
	require.NoError(t, check(set))
}
