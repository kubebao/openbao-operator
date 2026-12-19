//go:build integration

package integration

import (
	"path/filepath"
	"slices"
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

func TestPendingSelfInitRequestPublication(t *testing.T) {
	ns := newTestNamespace(t)
	cluster := newMinimalClusterObj(ns, "pending-input")
	cluster.Spec.SelfInit.Requests = []api.SelfInitRequest{{
		Name: "example", Operation: api.SelfInitOperationUpdate, Path: "sys/config/example",
		Data: &apiextensionsv1.JSON{Raw: []byte(`{"value":"original-input"}`)},
	}}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	controller := newControllerClient(t)
	key := client.ObjectKeyFromObject(cluster)
	cmKey := client.ObjectKey{Namespace: ns, Name: resourceidentity.ConfigInitMapName(cluster)}
	publish := func() (*corev1.ConfigMap, *appsv1.StatefulSet) {
		t.Helper()
		require.NoError(t, reconcileClusterResources(ctx, discardLogger(), controller, k8sScheme,
			cluster, newTestStatefulSetSpec(cluster)))
		var cm corev1.ConfigMap
		require.NoError(t, k8sClient.Get(ctx, cmKey, &cm))
		requireIntegrationOwnerProof(t, &cm, cluster)
		var sts appsv1.StatefulSet
		require.NoError(t, k8sClient.Get(ctx, key, &sts))
		require.EqualValues(t, 1, *sts.Spec.Replicas)
		return &cm, &sts
	}

	before, original := publish()
	require.Contains(t, before.Data[constants.OpenBaoConfigFileName], "original-input")
	requirePendingSelfInitFiles(t, &original.Spec.Template.Spec, before.Name)

	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	cluster.Spec.SelfInit.Requests[0].Data.Raw = []byte(`{"value":"corrected-input"}`)
	require.NoError(t, k8sClient.Update(ctx, cluster))
	after, current := publish()
	require.Equal(t, before.UID, after.UID)
	require.NotEqual(t, before.ResourceVersion, after.ResourceVersion)
	require.Contains(t, after.Data[constants.OpenBaoConfigFileName], "corrected-input")
	require.NotContains(t, after.Data[constants.OpenBaoConfigFileName], "original-input")

	// A request-only correction updates the input without triggering a template rollout.
	require.Equal(t, original.UID, current.UID)
	require.Equal(t, original.Spec.Template, current.Spec.Template)
}

func requirePendingSelfInitFiles(t *testing.T, pod *corev1.PodSpec, configMapName string) {
	t.Helper()
	volumes := make(map[string]corev1.VolumeSource)
	for _, v := range pod.Volumes {
		volumes[v.Name] = v.VolumeSource
	}
	require.NotNil(t, volumes["config-init"].ConfigMap)
	require.Equal(t, configMapName, volumes["config-init"].ConfigMap.Name)
	require.NotNil(t, volumes["config-rendered"].EmptyDir)

	// Follow the ConfigMap into the renderer and its separate output into OpenBao.
	require.Len(t, pod.InitContainers, 1)
	renderer := pod.InitContainers[0]
	require.Equal(t, "bao-config-init", renderer.Name)
	require.Contains(t, renderer.VolumeMounts, corev1.VolumeMount{
		Name: "config-init", ReadOnly: true, MountPath: "/etc/bao/config-init",
	})
	for flag, file := range map[string]string{
		"--self-init": "/etc/bao/config-init/config.hcl",
		"--output":    "/etc/bao/rendered-config/config.hcl",
	} {
		i := slices.Index(renderer.Args, flag)
		require.NotEqual(t, -1, i, "missing %s", flag)
		require.Less(t, i+1, len(renderer.Args))
		require.Equal(t, file, renderer.Args[i+1])
	}

	shared := corev1.VolumeMount{Name: "config-rendered", MountPath: "/etc/bao/rendered-config"}
	require.Contains(t, renderer.VolumeMounts, shared)
	require.Len(t, pod.Containers, 1)
	server := pod.Containers[0]
	require.Equal(t, constants.ContainerBao, server.Name)
	require.Contains(t, server.VolumeMounts, shared)
	require.Contains(t, server.Args, "-config=/etc/bao/rendered-config/config.hcl")
}

func TestTargetSelfInitMarkerSurvivesDiscoveryOutage(t *testing.T) {
	ns := newTestNamespace(t)
	cluster := newMinimalClusterObj(ns, "target-recovery")
	require.Equal(t, api.ControllerJWTModeTarget, cluster.Spec.ControllerJWTMode)
	require.True(t, cluster.Spec.SelfInit.OIDC.Enabled)
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	controller := newControllerClient(t)
	require.NoError(t, reconcileClusterResources(ctx, discardLogger(), controller, k8sScheme,
		cluster, newTestStatefulSetSpec(cluster)))
	key := client.ObjectKeyFromObject(cluster)
	cmKey := client.ObjectKey{Namespace: ns, Name: resourceidentity.ConfigInitMapName(cluster)}
	var input corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx, cmKey, &input))
	requireIntegrationOwnerProof(t, &input, cluster)
	require.NotEqual(t, constants.CompletedSelfInitConfig, input.Data[constants.OpenBaoConfigFileName])

	// A fresh controller without cached discovery data needs a working
	// discovery client only while the requests are still pending.
	reconcile := func() error {
		t.Helper()
		infra := app.NewInfraReconciler(app.InfraDependencies{
			Kubernetes: app.InfraKubernetesRuntime{
				Client: controller, APIReader: k8sClient, Scheme: k8sScheme,
				OperatorNamespace: testDefaultOperatorNS,
			},
		})
		var observed api.OpenBaoCluster
		require.NoError(t, k8sClient.Get(ctx, key, &observed))
		_, err := infra.Reconcile(ctx, discardLogger(), &observed)
		return err
	}
	require.ErrorContains(t, reconcile(), "OIDC discovery required")

	// Model an interruption between writing the marker and saving status.
	input.Data[constants.OpenBaoConfigFileName] = constants.CompletedSelfInitConfig
	require.NoError(t, controller.Update(ctx, &input))
	require.NoError(t, reconcile())
	var marker corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx, cmKey, &marker))
	require.Equal(t, input.ResourceVersion, marker.ResourceVersion)
	require.Equal(t, input.Data, marker.Data)
	var sts appsv1.StatefulSet
	require.NoError(t, k8sClient.Get(ctx, key, &sts))
	require.EqualValues(t, 1, *sts.Spec.Replicas)
}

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
		{"auth", "sys/auth/example", `{"type":"jwt"}`, "must use structured authMethod field"},
		{"structured", "sys/audit/stdout", `{"type":"file"}`, "must use structured auditDevice field"},
		{"slash", "/sys/audit/stdout", `{"type":"file"}`, "must use structured auditDevice field"},
		{"field", "sys/config/example", `{"display name":"sample"}`, "top-level data field names must be valid HCL identifiers"},
		{"profile", "sys/config/example", `{"item":{"eval_source":"file"}}`, "file-backed profile values are not allowed outside dataFrom"},
	} {
		request := api.SelfInitRequest{
			Name: "example", Operation: api.SelfInitOperationUpdate, Path: input.path,
			Data: &apiextensionsv1.JSON{Raw: []byte(input.data)},
		}
		for _, tc := range []selfInitUpgradeCase{
			{name: "active", wantError: input.rejection},
			{name: "pending-active", pending: true, wantError: input.rejection},
			{name: "absent", absent: true, wantError: input.rejection},
			{name: "status-only", status: true, wantComplete: true},
			{name: "marker-only", marker: true, wantComplete: true},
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
	name                   string
	marker, status, absent bool
	pending, foreign       bool
	wantError              string
	wantComplete           bool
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
	pod := createRegisteredBootstrapVoter(t, c, &sts)
	if tc.pending {
		pod.Labels[portopenbao.LabelInitialized] = testFalseString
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
	if tc.wantComplete && (tc.status || pass == 2) {
		require.EqualValues(t, 3, *current.Spec.Replicas)
	} else {
		require.EqualValues(t, 1, *current.Spec.Replicas)
	}
}
