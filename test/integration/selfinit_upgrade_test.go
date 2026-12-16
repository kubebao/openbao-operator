//go:build integration

package integration

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/raft"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

func TestSelfInitAfterRendererUpgrade(t *testing.T) {
	// Model existing Shared clusters. New clusters require Target mode.
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	ns := createNamespace(t, ctx, c)
	typed, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	newInfra := func() app.SubReconciler {
		return app.NewInfraReconciler(app.InfraDependencies{
			Kubernetes: app.InfraKubernetesRuntime{
				Client: c, APIReader: c, Scheme: scheme,
				OperatorNamespace: testDefaultOperatorNS,
			},
		})
	}

	for _, input := range []struct{ name, path, data, rejection string }{
		{"file", "sys/config/example", `{"value":{"eval_source":"file","eval_type":"string"}}`, "file-backed profile values"},
		{"structured", "/sys/audit/stdout", `{"type":"file"}`, "must use structured auditDevice field"},
	} {
		request := api.SelfInitRequest{
			Name: "example", Operation: api.SelfInitOperationUpdate, Path: input.path,
			Data: &apiextensionsv1.JSON{Raw: []byte(input.data)},
		}
		for _, tc := range []selfInitUpgradeCase{
			{name: "active", wantError: input.rejection},
			{name: "pending-active", pending: true, wantError: input.rejection},
			{name: "legacy", legacy: true, wantError: input.rejection},
			{name: "absent", absent: true, wantError: input.rejection},
			{name: "status-only", legacy: true, status: true, wantComplete: true},
			{name: "marker-only", marker: true, wantComplete: true},
			{name: "legacy-marker", marker: true, legacy: true},
			{name: "pending-marker", marker: true, pending: true},
			{name: "foreign-marker", marker: true, foreign: true, wantError: "requires managed controller owner"},
		} {
			t.Run(input.name+"-"+tc.name, func(t *testing.T) {
				cluster := newMinimalClusterObj(ns, input.name+"-"+tc.name)
				before := tc.prepare(t, c, newInfra(), cluster, request)
				key := client.ObjectKeyFromObject(cluster)
				// Only a later pass can use newly published status to lift the one-voter cap.
				for pass := 1; pass <= 2; pass++ {
					raftManager := raft.NewManager(typed, unexpectedBootstrapClient{t}, nil)
					manager, err := initmanager.NewManager(config, typed, nil, raftManager)
					require.NoError(t, err)
					storage := app.NewStorageReconciler(app.StorageDependencies{
						Resources: app.StorageResourceRuntime{Client: c},
					})
					var observed api.OpenBaoCluster
					require.NoError(t, c.Get(ctx, key, &observed))
					_, err = app.RunWorkloadReconcilers(ctx, c, c, discardLogger(), &observed, observed.DeepCopy(),
						[]app.SubReconciler{newInfra(), storage, manager}, nil, nil, app.DefaultWorkloadResultPolicy())
					if tc.wantError != "" {
						require.ErrorContains(t, err, tc.wantError)
					} else {
						require.NoError(t, err)
					}
					tc.check(t, c, key, before, pass)
				}
			})
		}
	}
}

type selfInitUpgradeCase struct {
	name                     string
	marker, status, absent   bool
	legacy, pending, foreign bool
	wantError                string
	wantComplete             bool
}

func (tc selfInitUpgradeCase) prepare(
	t *testing.T, c client.Client, infra app.SubReconciler, cluster *api.OpenBaoCluster, request api.SelfInitRequest,
) *corev1.ConfigMap {
	t.Helper()
	cluster.Spec.ControllerJWTMode = api.ControllerJWTModeShared
	cluster.Spec.SelfInit.OIDC = nil
	require.NoError(t, c.Create(ctx, cluster))
	createTLSSecretForClient(t, ctx, c, cluster.Namespace, cluster.Name)
	createCASecretForClient(t, ctx, c, cluster.Namespace, cluster.Name, []byte("test-ca"))
	key := client.ObjectKeyFromObject(cluster)
	cmKey := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}

	// Publish a usable template first. Then simulate the stored request
	// that the upgraded renderer rejects. The Pod never runs the input.
	_, err := infra.Reconcile(ctx, discardLogger(), cluster)
	require.NoError(t, err)
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &sts))
	require.EqualValues(t, 1, *sts.Spec.Replicas)
	require.NotEmpty(t, sts.Annotations[constants.AnnotationBootstrapCreationID])
	if tc.legacy {
		delete(sts.Annotations, constants.AnnotationBootstrapCreationID)
		delete(sts.Spec.Template.Annotations, constants.AnnotationBootstrapCreationID)
		require.NoError(t, c.Update(ctx, &sts))
	}
	pod := createRegisteredBootstrapVoter(t, c, &sts)
	if tc.pending {
		const uninitialized = "false"
		pod.Labels[portopenbao.LabelInitialized] = uninitialized
		pod.Labels[portopenbao.LabelSealed] = testTrueString
		require.NoError(t, c.Update(ctx, pod))
	}
	require.NoError(t, c.Get(ctx, key, cluster))
	cluster.Spec.SelfInit.Requests = []api.SelfInitRequest{request}
	require.NoError(t, c.Update(ctx, cluster))
	var before corev1.ConfigMap
	require.NoError(t, c.Get(ctx, cmKey, &before))
	require.NotEqual(t, constants.CompletedSelfInitConfig, before.Data[constants.OpenBaoConfigFileName])
	if tc.marker {
		before.Data[constants.OpenBaoConfigFileName] = constants.CompletedSelfInitConfig
		if tc.foreign {
			before.Annotations[constants.AnnotationOpenBaoOwnerUID] = "previous-cluster-uid"
		}
		require.NoError(t, c.Update(ctx, &before))
	}
	if tc.status {
		cluster.Status.Initialized, cluster.Status.SelfInitialized = true, true
		require.NoError(t, c.Status().Update(ctx, cluster))
	}
	if tc.status || tc.absent {
		require.NoError(t, c.Delete(ctx, &before))
	}

	return &before
}

func (tc selfInitUpgradeCase) check(
	t *testing.T, c client.Client, key client.ObjectKey, before *corev1.ConfigMap, pass int,
) {
	t.Helper()
	var live api.OpenBaoCluster
	require.NoError(t, c.Get(ctx, key, &live))
	require.Equal(t, tc.wantComplete, live.Status.Initialized)
	require.Equal(t, tc.wantComplete, live.Status.SelfInitialized)

	var after corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKeyFromObject(before), &after)
	if tc.absent {
		require.True(t, apierrors.IsNotFound(err), "unexpected ConfigMap lookup result: %v", err)
	} else {
		require.NoError(t, err)
		if tc.status {
			require.Equal(t, constants.CompletedSelfInitConfig, after.Data[constants.OpenBaoConfigFileName])
		} else {
			require.Equal(t, before.ResourceVersion, after.ResourceVersion)
		}
	}
	var current appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &current))
	if tc.legacy {
		require.Empty(t, current.Annotations[constants.AnnotationBootstrapCreationID])
	}
	if tc.wantComplete && (tc.status || pass == 2) {
		require.EqualValues(t, 3, *current.Spec.Replicas)
	} else {
		require.EqualValues(t, 1, *current.Spec.Replicas)
	}
}
