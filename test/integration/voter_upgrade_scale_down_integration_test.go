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

func TestVoterUpgradeDuringStagedScaleDown(t *testing.T) {
	const restartAt = "2026-12-11T12:00:00Z"
	t.Run("version change", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, "", false)
	})
	t.Run("defer the read restart until both decrements finish", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, restartAt, false)
	})
	t.Run("read replica finishes restarting before the replica edit", func(t *testing.T) {
		testVoterUpgradeDuringStagedScaleDown(t, restartAt, true)
	})
}

func testVoterUpgradeDuringStagedScaleDown(t *testing.T, restartAt string, laterScaleDown bool) {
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
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized = true
		s.CurrentVersion = cluster.Spec.Version
	})

	operator := newControllerClient(t)
	raft := &voterScaleDownRecorder{}
	infra := app.NewInfraReconciler(app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
		},
		OIDC: app.InfraOIDCRuntime{
			OIDCIssuer: cfg.Host, OIDCDiscoveryURL: cfg.Host, OIDCDiscoveryCAPEM: string(cfg.CAData),
		},
		ScaleDown: app.InfraScaleDownRuntime{Runtime: raft},
	})
	key := client.ObjectKeyFromObject(cluster)
	sts := &appsv1.StatefulSet{}
	reconcile := func() {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		require.Nil(t, cluster.Status.Upgrade)
		_, err := infra.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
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

	original := sts.Spec.Template.DeepCopy()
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
	reportFrozen := func(replicas int32) {
		t.Helper()
		require.Equal(t, replicas, *sts.Spec.Replicas)
		sts.Status = appsv1.StatefulSetStatus{
			ObservedGeneration: sts.Generation, Replicas: replicas, ReadyReplicas: replicas, CurrentReplicas: replicas,
			CurrentRevision: "old", UpdateRevision: "new",
		}
		require.NoError(t, k8sClient.Status().Update(ctx, sts))
	}
	if laterScaleDown {
		checkReader(restartAt)
		reportFrozen(5)
		cluster.Spec.Replicas = 3
		require.NoError(t, k8sClient.Update(ctx, cluster))
		reconcile()
		require.Empty(t, raft.steps)
		require.Equal(t, fmt.Sprint(cluster.Generation), sts.Annotations[constants.AnnotationClusterGeneration])
		reconcile()
	}
	require.Equal(t, [][2]int32{{5, 4}}, raft.steps)
	require.EqualValues(t, 4, *sts.Spec.Replicas)
	if laterScaleDown {
		require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
		reportFrozen(4)
		reconcile()
		reportFrozen(3)
		reconcile()
	} else {
		// Reductions never publish pending changes. Check every count and
		// the subsequent publication separately.
		require.Equal(t, *original, sts.Spec.Template)
		checkReader("")
		settle(sts, "old")
		reconcile()
		require.EqualValues(t, 3, *sts.Spec.Replicas)
		require.Equal(t, *original, sts.Spec.Template)
		checkReader("")
		settle(sts, "old")
		reconcile()
		checkReader(restartAt)
	}
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	require.EqualValues(t, 3, *sts.Spec.Replicas)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
	requireFrozenVoterWrites(t, stream, sts, cluster.Spec.Image)

	if restartAt != "" {
		// Once AdminOps completes the upgrade, publish the pending voter restart.
		settle(sts, "new")
		updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
			s.CurrentVersion = newVersion
		})
		reconcile()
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
