//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

type voterScaleDownRecorder struct {
	steps         [][2]int32
	afterPrepare  func()
	alreadyAbsent bool
}

func (r *voterScaleDownRecorder) PrepareScaleDown(
	_ context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32, _ func(context.Context) error,
) (bool, error) {
	r.steps = append(r.steps, [2]int32{from, to})
	if r.afterPrepare != nil {
		r.afterPrepare()
	}
	return !r.alreadyAbsent, nil
}

func TestResizeWaitsForReplacementIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		count   int32
		version string
	}{
		{"reduce", 3, scaleDownInitialVersion},
		{"grow before upgrade", 7, scaleDownTargetVersion},
		{"upgrade", 5, scaleDownTargetVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 5)
			c := f.cluster
			f.reportSettledPool(t, f.original)
			// Creation succeeded but the controller lost its status write.
			before := c.DeepCopy()
			c.Status.Installation().Voters.StatefulSetUID = "old-set"
			require.NoError(t, app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, c, "lost status write"))
			key := client.ObjectKeyFromObject(c)
			require.NoError(t, k8sClient.Get(ctx, key, c))
			c.Spec.Replicas = tc.count
			f.updateVersion(t, tc.version)
			err := reconcilePreparedPools(f.deps, c)
			require.Empty(t, f.raft.steps)
			live := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, key, live))
			require.Equal(t, f.original.Generation, live.Generation)
			require.ErrorContains(t, err, "cannot confirm replacement StatefulSet")

			c.Spec.Replicas = 5
			f.updateVersion(t, scaleDownInitialVersion)
			rebound := f.reconcile(t)
			rebound.Status.ObservedGeneration = rebound.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, rebound))
			require.NoError(t, k8sClient.Get(ctx, key, c))
			require.Equal(t, string(f.original.UID), c.Status.Installation().Voters.StatefulSetUID)
			c.Spec.Replicas = 3
			f.updateVersion(t, scaleDownInitialVersion)
			require.EqualValues(t, 4, *f.reconcile(t).Spec.Replicas)
			require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
		})
	}
}

func TestVoterScaleDownWaitsForUpgradeRetirement(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"checkpoint", "cleanup", "lock only"} {
		t.Run(state, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 5)
			c := f.cluster
			c.Spec.Replicas = 3
			require.NoError(t, k8sClient.Update(ctx, c))
			updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
				completed := metav1.Now()
				if state != "lock only" {
					s.Upgrade = &api.UpgradeProgress{CompletedAt: &completed, FromVersion: "2.7.1", TargetVersion: s.CurrentVersion}
				}
				if state != "checkpoint" {
					s.OperationLock = &api.OperationLockStatus{
						Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder, AcquiredAt: &completed,
					}
				}
			})
			// A successful checkpoint can still have a step-down executor.
			held := f.reconcile(t)
			require.Empty(t, f.raft.steps, "do not start Raft removal during cleanup")
			require.Equal(t, f.original.Spec, held.Spec)
			updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
				s.Upgrade = nil
				s.OperationLock = nil
			})
			require.EqualValues(t, 4, *f.reconcile(t).Spec.Replicas)
			require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
		})
	}
}

func TestVoterUpgradeDuringStagedScaleDown(t *testing.T) {
	t.Parallel()
	const restartAt = "2026-12-11T12:00:00Z"
	t.Run("upgrade at five before reducing to three", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, "", false, 3)
	})
	t.Run("reader restart and reduction", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, restartAt, false, 3)
	})
	t.Run("reduction requested after publication", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, restartAt, true, 3)
	})
	t.Run("withdraw the reduction before completion", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, "", false, 5)
	})
}

func testVoterUpgradeDuringStagedScaleDown(t *testing.T, restartAt string, laterScaleDown bool, finalCount int32) {
	t.Helper()
	const oldVersion, newVersion = "2.7.2", "2.7.3"
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Replicas = 5
	cluster.Spec.Version = oldVersion
	cluster.Spec.Image = "openbao/openbao:" + oldVersion
	if restartAt != "" {
		cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	createUnsealKey(t, cluster)
	createVoterClaims(t, cluster)
	if cluster.Spec.ReadReplicas != nil {
		createPoolClaims(t, cluster, resourceidentity.ReadReplicaStatefulSetName(cluster), cluster.Spec.ReadReplicas.Replicas)
	}
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized = true
		s.CurrentVersion = cluster.Spec.Version
	})

	operator := newControllerClient(t)
	raft := &rolloutScaleDownRaft{voters: 5, index: 10}
	deps := app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
		},
		OIDC:      envtestOIDC(),
		ScaleDown: app.InfraScaleDownRuntime{Runtime: raft, Membership: raft},
	}
	key := client.ObjectKeyFromObject(cluster)
	sts := &appsv1.StatefulSet{}
	reconcile := func() {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		require.Nil(t, cluster.Status.Upgrade)
		require.NoError(t, reconcilePreparedPools(deps, cluster))
		require.NoError(t, k8sClient.Get(ctx, key, sts))
	}
	// Envtest has no StatefulSet controller. Report when a pool finishes a rollout.
	settle := func(pool *appsv1.StatefulSet, revision string) {
		t.Helper()
		count := *pool.Spec.Replicas
		pool.Status = appsv1.StatefulSetStatus{
			ObservedGeneration: pool.Generation, Replicas: count, ReadyReplicas: count,
			CurrentReplicas: count, UpdatedReplicas: count, CurrentRevision: revision, UpdateRevision: revision,
		}
		require.NoError(t, k8sClient.Status().Update(ctx, pool))
	}
	reconcile()
	settle(sts, "old")
	watchCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	stream, err := operator.Watch(watchCtx, &appsv1.StatefulSetList{}, client.InNamespace(ns),
		client.MatchingFields{"metadata.name": sts.Name},
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: sts.ResourceVersion}})
	require.NoError(t, err)
	defer stream.Stop()

	if !laterScaleDown {
		cluster.Spec.Replicas = 3
	}
	cluster.Spec.Version = newVersion
	cluster.Spec.Image = "openbao/openbao:" + newVersion
	if restartAt != "" {
		cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: restartAt}
	}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	reconcile()
	checkReader := func(want string) {
		t.Helper()
		if restartAt == "" {
			return
		}
		read := &appsv1.StatefulSet{}
		readKey := client.ObjectKey{Namespace: ns, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
		require.NoError(t, k8sClient.Get(ctx, readKey, read))
		require.Equal(t, want, read.Spec.Template.Annotations[constants.AnnotationRestartAt])
		if want != "" {
			settle(read, "restarted")
		}
	}
	checkReader(restartAt)
	require.Empty(t, raft.steps)
	require.EqualValues(t, 5, *sts.Spec.Replicas)
	require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 5, ReadyReplicas: 5, CurrentReplicas: 5,
		CurrentRevision: "old", UpdateRevision: "new",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	if laterScaleDown || finalCount == 5 {
		cluster.Spec.Replicas = finalCount
		require.NoError(t, k8sClient.Update(ctx, cluster))
	}
	reconcile()
	require.Equal(t, fmt.Sprint(cluster.Generation), sts.Annotations[constants.AnnotationClusterGeneration])
	reconcile()
	require.Empty(t, raft.steps)
	require.EqualValues(t, 5, *sts.Spec.Replicas)
	require.EqualValues(t, 5, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	requireFrozenVoterWrites(t, stream, sts, cluster.Spec.Image)

	role := &rbacv1.Role{}
	roleName := resourceidentity.ServiceAccountName(cluster) + "-role"
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: roleName}, role))
	var podNames []string
	for _, rule := range role.Rules {
		if len(rule.Resources) == 1 && rule.Resources[0] == "pods" {
			podNames = append(podNames, rule.ResourceNames...)
		}
	}
	require.Contains(t, podNames, "voters-3")
	require.Contains(t, podNames, "voters-4")
	require.NotContains(t, podNames, "voters-5")

	// Simulate completed activation. A settled StatefulSet alone cannot
	// authorize a removal before Lifecycle verifies the installed version.
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 0
	require.NoError(t, operator.Update(ctx, sts))
	settle(sts, "new")
	reconcile()
	require.Empty(t, raft.steps)
	require.EqualValues(t, 5, *sts.Spec.Replicas)
	// With no recorded attempt, the controller contains the partition
	// again. A new generation must be observed before any reduction.
	require.EqualValues(t, 5, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	settle(sts, "new")
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.CurrentVersion = newVersion
	})
	published := sts.Spec.Template.DeepCopy()
	for count := int32(5); count > finalCount; count-- {
		reconcile()
		require.Equal(t, count-1, *sts.Spec.Replicas)
		require.Equal(t, *published, sts.Spec.Template)
		settle(sts, "new")
	}
	reconcile()
	require.Equal(t, finalCount, *sts.Spec.Replicas)
	if finalCount == 5 {
		require.Empty(t, raft.steps)
	} else {
		require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	}
	if restartAt != "" {
		require.Equal(t, restartAt, sts.Spec.Template.Annotations[constants.AnnotationRestartAt])
	}
}

func requireFrozenVoterWrites(t *testing.T, stream watch.Interface, sts *appsv1.StatefulSet, targetImage string) {
	t.Helper()
	// A later correction cannot undo a replacement triggered by an intermediate write.
	for event := range stream.ResultChan() {
		require.Equal(t, watch.Modified, event.Type)
		written, ok := event.Object.(*appsv1.StatefulSet)
		require.True(t, ok)
		require.Equal(t, sts.UID, written.UID)
		require.EqualValues(t, 5, *written.Spec.Replicas, "all five voters must upgrade before any reduction")
		image := ""
		for _, container := range written.Spec.Template.Spec.Containers {
			if container.Name == constants.ContainerBao {
				image = container.Image
			}
		}
		require.NotEmpty(t, image)
		require.Equal(t, written.Annotations[constants.AnnotationResolvedMainImage], image)
		if image == targetImage {
			require.Empty(t, written.Spec.Template.Annotations[constants.AnnotationRestartAt])
			rolling := written.Spec.UpdateStrategy.RollingUpdate
			require.NotNil(t, rolling)
			require.NotNil(t, rolling.Partition)
			require.GreaterOrEqual(t, *rolling.Partition, *written.Spec.Replicas,
				"the new version must stay frozen until AdminOps starts")
		}
		if written.ResourceVersion == sts.ResourceVersion {
			return
		}
	}
	t.Fatal("watch ended before the final StatefulSet write")
}
