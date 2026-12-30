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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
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
		c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
		c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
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
	if joined {
		c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: spec.Revision})
	}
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
	prior := *proof
	require.NoError(t, reconcile())
	recovered := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, recovered))
	require.NotEqual(t, sts.UID, recovered.UID)
	require.Equal(t, sts.Spec.Template, recovered.Spec.Template)
	// Recovery reuses an accepted installation. It can rebind the same
	// evidence without treating the new Pods as ready or adopting an edit.
	want := prior
	want.StatefulSetUID = string(recovered.UID)
	want.Generation = recovered.Generation
	require.Equal(t, &want, installedPool(c, spec.Pool))
	require.Zero(t, recovered.Status.ReadyReplicas)

	// A crash can lose the status write after Create. A fresh manager must
	// verify the original request before staging a new configuration.
	*installedPool(c, spec.Pool) = prior
	m = NewManager(live, testScheme, "")
	require.ErrorIs(t, m.EnsureStatefulSet(ctx, logr.Discard(), c, "unverified edit", spec), ErrStatefulSetPrerequisitesMissing)
	stored := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, stored))
	require.Equal(t, recovered.Spec, stored.Spec)
	require.Equal(t, &prior, installedPool(c, spec.Pool))
	require.NoError(t, reconcile())
	require.Equal(t, &want, installedPool(c, spec.Pool))
}
