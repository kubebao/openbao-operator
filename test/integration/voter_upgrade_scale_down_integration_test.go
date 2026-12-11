//go:build integration

package integration

import (
	"context"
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
)

type voterScaleDownRecorder struct {
	steps [][2]int32
}

func (r *voterScaleDownRecorder) PrepareScaleDown(
	_ context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32,
) error {
	r.steps = append(r.steps, [2]int32{from, to})
	return nil
}

func TestVoterUpgradeDuringStagedScaleDown(t *testing.T) {
	const oldVersion, newVersion = "2.7.2", "2.7.3"
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Replicas = 5
	cluster.Spec.Version = oldVersion
	cluster.Spec.Image = "openbao/openbao:" + oldVersion
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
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
	reconcile()
	// Envtest has no StatefulSet controller. All voters run the old revision.
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 5, ReadyReplicas: 5, CurrentReplicas: 5, UpdatedReplicas: 5,
		CurrentRevision: "old", UpdateRevision: "old",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	watchCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	stream, err := operator.Watch(watchCtx, &appsv1.StatefulSetList{}, client.InNamespace(ns),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: sts.ResourceVersion}})
	require.NoError(t, err)
	defer stream.Stop()

	cluster.Spec.Replicas = 3
	cluster.Spec.Version = newVersion
	cluster.Spec.Image = "openbao/openbao:" + newVersion
	require.NoError(t, k8sClient.Update(ctx, cluster))
	reconcile()
	require.EqualValues(t, 4, *sts.Spec.Replicas)
	require.Equal(t, [][2]int32{{5, 4}}, raft.steps)
	require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 4, ReadyReplicas: 4, CurrentReplicas: 4,
		CurrentRevision: "old", UpdateRevision: "new",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	reconcile()
	require.EqualValues(t, 3, *sts.Spec.Replicas)
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3,
		CurrentRevision: "old", UpdateRevision: "new",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	reconcile()
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	require.EqualValues(t, 3, *sts.Spec.Replicas)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])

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
		if image == cluster.Spec.Image {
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
