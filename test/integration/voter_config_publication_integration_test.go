//go:build integration

package integration

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestVoterConfigWaitsForTemplatePublication(t *testing.T) {
	testVoterConfigPublication(t, "2.7.2", "2.7.3", "")
}

func TestVoterConfigRecoversWhileVersionQueued(t *testing.T) {
	testVoterConfigPublication(t, "2.6.4", "2.6.5", "2.7.0")
}

func testVoterConfigPublication(t *testing.T, oldVersion, newVersion, queued string) {
	t.Helper()
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Version = oldVersion
	cluster.Spec.Image = "openbao/openbao:" + oldVersion
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	createUnsealKey(t, cluster)
	createVoterClaims(t, cluster)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized = true
		s.CurrentVersion = oldVersion
	})

	operator := newControllerClient(t)
	deps := app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
		},
		OIDC: app.InfraOIDCRuntime{
			OIDCIssuer: cfg.Host, OIDCDiscoveryURL: cfg.Host, OIDCDiscoveryCAPEM: string(cfg.CAData),
		},
	}
	key := client.ObjectKeyFromObject(cluster)
	configKey := client.ObjectKey{Namespace: ns, Name: resourceidentity.ConfigMapName(cluster)}
	reconcile := func() (*appsv1.StatefulSet, *corev1.ConfigMap) {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, key, cluster))
		err := reconcilePreparedPools(deps, cluster)
		require.NoError(t, err)
		sts, cm := &appsv1.StatefulSet{}, &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, key, sts))
		require.NoError(t, k8sClient.Get(ctx, configKey, cm))
		requireIntegrationOwnerProof(t, cm, cluster)
		voterStartupSource(t, sts, cm)
		return sts, cm
	}

	// Envtest has no StatefulSet controller. Report the observed revisions at each step.
	sts, _ := reconcile()
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3, UpdatedReplicas: 3,
		CurrentRevision: "old", UpdateRevision: "old",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	cluster.Spec.Version = newVersion
	cluster.Spec.Image = "openbao/openbao:" + newVersion
	require.NoError(t, k8sClient.Update(ctx, cluster))
	published, config := reconcile()
	require.Equal(t, cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10),
		published.Annotations[constants.AnnotationClusterGeneration])
	published.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: published.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3,
		CurrentRevision: "old", UpdateRevision: "new",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Upgrade = &api.UpgradeProgress{FromVersion: oldVersion, TargetVersion: newVersion, CurrentPartition: 3}
		if queued != "" {
			s.Upgrade.ExecutionID = "accepted"
			s.Upgrade.Inputs = &api.RollingUpgradeInputs{Replicas: 3, Image: cluster.Spec.Image}
		}
	})

	// A resource-only edit changes the template but leaves the published HCL reproducible.
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	if queued != "" {
		cluster.Spec.Version = queued
		cluster.Spec.Image = "openbao/openbao:" + queued
	}
	cluster.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("150m")},
	}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.NoError(t, operator.Delete(ctx, config))
	frozen, restored := reconcile()
	require.Equal(t, published.Spec.Template, frozen.Spec.Template)
	require.NotEqual(t, config.UID, restored.UID)
	require.Equal(t, config.Data, restored.Data)
	if queued != "" {
		require.Equal(t, queued, cluster.Spec.Version)
		require.Equal(t, newVersion, cluster.Status.Upgrade.TargetVersion)
		require.NotContains(t, voterStartupSource(t, frozen, restored), "tls_auto_reload")
		return
	}

	cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	held, unchanged := reconcile()
	require.Equal(t, published.Spec.Template, held.Spec.Template)
	require.Equal(t, published.Annotations[constants.AnnotationClusterGeneration],
		held.Annotations[constants.AnnotationClusterGeneration])
	// Even a transient HCL edit followed by a revert would change the resource version.
	require.Equal(t, restored.ResourceVersion, unchanged.ResourceVersion)

	// A missing ConfigMap cannot be recovered from a different configuration.
	require.NoError(t, operator.Delete(ctx, unchanged))
	err := reconcilePreparedPools(deps, cluster)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, configKey, &corev1.ConfigMap{})))

	held.Status.CurrentRevision = held.Status.UpdateRevision
	held.Status.UpdatedReplicas = 3
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.CurrentVersion = newVersion
		s.Upgrade = nil
	})
	// A completed upgrade can still recreate an old Pod before the next
	// rollout. Recover its accepted input before staging a different one.
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	err = reconcilePreparedPools(deps, cluster)
	require.ErrorContains(t, err, "restore ConfigMap")
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, configKey, &corev1.ConfigMap{})))
	cluster.Spec.Configuration = nil
	require.NoError(t, k8sClient.Update(ctx, cluster))
	recovered, _ := reconcile()
	recovered.Status.ObservedGeneration = recovered.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, recovered))
	cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	updated, changed := reconcile()
	require.NotContains(t, voterStartupSource(t, recovered, changed), `"debug"`)
	require.Contains(t, voterStartupSource(t, updated, changed), `"debug"`)
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10), updated.Annotations[constants.AnnotationClusterGeneration])
}
