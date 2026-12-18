//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/raft"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/bootstrap"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

func TestSelfInitCompletionDuringDiscoveryOutage(t *testing.T) {
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	cluster := newMinimalClusterObj(createNamespace(t, ctx, c), "oidc-outage")
	require.NoError(t, c.Create(ctx, cluster))
	typed, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	manager, err := initmanager.NewManager(config, typed, nil, completionRaft{t})
	require.NoError(t, err)
	discoveryErr := errors.New("signing keys unavailable")
	available := true
	lookups := 0
	denied := false
	applications := app.NewRuntimeApplications(app.RuntimeApplicationsConfig{
		Kubernetes: app.RuntimeKubernetesConfig{
			Client: c, APIReader: c, Scheme: scheme, RestConfig: config, OperatorNamespace: "openbao-operator-system",
		},
		OpenBao: app.RuntimeOpenBaoConfig{InitManager: manager},
		OIDC: app.RuntimeOIDCConfig{
			Issuer: config.Host, JWTKeys: []string{"startup-key"},
			DiscoveryStatusCode: func(error) (int, bool) { return http.StatusForbidden, denied },
			Discover: func(context.Context, *rest.Config) (*app.OIDCConfig, error) {
				lookups++
				if !available {
					return nil, discoveryErr
				}
				return &app.OIDCConfig{IssuerURL: config.Host, JWKSKeys: []string{"published-key"}}, nil
			},
		},
	})
	key := client.ObjectKeyFromObject(cluster)
	cmKey := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}
	reconcile := func() (*api.OpenBaoCluster, *appsv1.StatefulSet, *corev1.ConfigMap) {
		t.Helper()
		var observed, live api.OpenBaoCluster
		require.NoError(t, c.Get(ctx, key, &observed))
		result, err := applications.ReconcileWorkload(ctx, discardLogger(), &observed, observed.DeepCopy(), nil)
		require.NoError(t, err)
		if !observed.Status.Initialized {
			require.Positive(t, result.RequeueAfter, "Workload does not watch voter Pods")
		}
		var sts appsv1.StatefulSet
		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, key, &live))
		require.NoError(t, c.Get(ctx, key, &sts))
		require.NoError(t, c.Get(ctx, cmKey, &cm))
		return &live, &sts, &cm
	}

	_, initial, inputs := reconcile()
	require.EqualValues(t, 1, *initial.Spec.Replicas)
	require.Contains(t, inputs.Data[constants.OpenBaoConfigFileName], "published-key")
	available = false
	pod := createRegisteredBootstrapVoter(t, c, initial)
	pod.Labels[portopenbao.LabelInitialized] = testFalseString
	require.NoError(t, c.Update(ctx, pod))
	pending, _, unchanged := reconcile()
	require.False(t, pending.Status.Initialized || pending.Status.SelfInitialized)
	require.NotNil(t, pending.Status.Workload)
	require.NotNil(t, pending.Status.Workload.LastError)
	require.Contains(t, pending.Status.Workload.LastError.Message, discoveryErr.Error())
	require.Equal(t, inputs.ResourceVersion, unchanged.ResourceVersion)

	denied = true
	blocked, _, unchanged := reconcile()
	require.Equal(t, constants.ReasonOIDCBootstrapConfigurationInvalid, blocked.Status.Workload.LastError.Reason)
	require.Equal(t, inputs.ResourceVersion, unchanged.ResourceVersion)

	pod.Labels[portopenbao.LabelInitialized] = testTrueString
	require.NoError(t, c.Update(ctx, pod))
	confirmed, held, marker := reconcile()
	require.True(t, confirmed.Status.Initialized && confirmed.Status.SelfInitialized)
	require.EqualValues(t, 1, *held.Spec.Replicas)
	require.Equal(t, inputs.UID, marker.UID)
	require.Equal(t, constants.CompletedSelfInitConfig, marker.Data[constants.OpenBaoConfigFileName])
	require.Equal(t, 4, lookups)

	_, expanded, preserved := reconcile()
	require.Equal(t, cluster.Spec.Replicas, *expanded.Spec.Replicas)
	require.Equal(t, marker.ResourceVersion, preserved.ResourceVersion)
	require.Equal(t, 4, lookups)
}

type completionRaft struct{ t *testing.T }

func (r completionRaft) ConfigureAutopilot(context.Context, logr.Logger, *api.OpenBaoCluster, string) error {
	r.t.Fatal("self-init must not run standard initialization")
	return nil
}

func (completionRaft) ReconcileAutopilotConfig(context.Context, logr.Logger, *api.OpenBaoCluster) error {
	return nil
}

func TestSelfInitCompletionAfterRestart(t *testing.T) {
	// Only existing Shared clusters can withdraw these requests. Create the
	// fixtures before the admission policy starts requiring Target on create.
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	ns := createNamespace(t, ctx, c)
	typed, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	const retainedResult = "retained"
	names := []string{"unchanged", "disabled", retainedResult}
	for _, name := range names {
		cluster := newMinimalClusterObj(ns, name)
		cluster.Spec.ControllerJWTMode = api.ControllerJWTModeShared
		cluster.Spec.SelfInit.OIDC = nil
		require.NoError(t, c.Create(ctx, cluster))
		createTLSSecretForClient(t, ctx, c, ns, name)
		createCASecretForClient(t, ctx, c, ns, name, []byte("test-ca"))
	}
	installControllerJWTAdmission(t, c, ns)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			key := client.ObjectKey{Namespace: ns, Name: name}
			load := func() *api.OpenBaoCluster {
				t.Helper()
				var live api.OpenBaoCluster
				require.NoError(t, c.Get(ctx, key, &live))
				return &live
			}
			resources := func(cluster *api.OpenBaoCluster) *appsv1.StatefulSet {
				t.Helper()
				require.NoError(t, reconcileClusterResources(ctx, discardLogger(), c, scheme,
					cluster, newTestStatefulSetSpec(cluster)))
				var sts appsv1.StatefulSet
				require.NoError(t, c.Get(ctx, key, &sts))
				return &sts
			}
			reconcile := func(observed *api.OpenBaoCluster, complete bool) *api.OpenBaoCluster {
				t.Helper()
				raftManager := raft.NewManager(typed, unexpectedBootstrapClient{t}, nil)
				manager, err := initmanager.NewManager(config, typed, nil, raftManager)
				require.NoError(t, err)
				desired := observed.DeepCopy()
				_, err = manager.Reconcile(ctx, discardLogger(), desired)
				require.NoError(t, err)
				require.Equal(t, complete, desired.Status.Initialized)
				require.Equal(t, complete, desired.Status.SelfInitialized)
				return desired
			}

			cluster := load()
			resultKey := client.ObjectKey{Namespace: ns, Name: name + constants.SuffixRootToken}
			var retained corev1.Secret
			if name == retainedResult {
				// Retain removes the controller reference and keeps the previous cluster's UID.
				retained = corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: resultKey.Name, Namespace: ns,
						Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: "previous"},
					},
					Immutable: ptr.To(true),
					Data:      map[string][]byte{"token": []byte("previous-result")},
				}
				require.NoError(t, c.Create(ctx, &retained))
			}
			sts := resources(cluster)
			require.EqualValues(t, 1, *sts.Spec.Replicas)
			pod := createRegisteredBootstrapVoter(t, c, sts)
			// Stop after Init commits the ConfigMap. Discard its unpersisted flags.
			reconcile(cluster, true)
			cmKey := client.ObjectKey{Namespace: ns, Name: resourceidentity.ConfigInitMapName(cluster)}
			var marker corev1.ConfigMap
			require.NoError(t, c.Get(ctx, cmKey, &marker))
			require.Equal(t, constants.CompletedSelfInitConfig, marker.Data[constants.OpenBaoConfigFileName])
			if name == "disabled" || name == retainedResult {
				cluster.Spec.SelfInit = nil
				require.NoError(t, c.Update(ctx, cluster))
			}
			live := load()
			require.False(t, live.Status.Initialized || live.Status.SelfInitialized)
			require.EqualValues(t, 1, *resources(live).Spec.Replicas)
			var preserved corev1.ConfigMap
			require.NoError(t, c.Get(ctx, cmKey, &preserved))
			require.Equal(t, marker.ResourceVersion, preserved.ResourceVersion)

			// The marker retires input. A fresh server observation authorizes status.
			pod.Labels[portopenbao.LabelInitialized] = testFalseString
			require.NoError(t, c.Update(ctx, pod))
			reconcile(live, false)
			pod.Labels[portopenbao.LabelInitialized] = testTrueString
			require.NoError(t, c.Update(ctx, pod))
			confirmed := reconcile(live, true)
			require.NoError(t, app.PatchWorkloadOwnedFields(ctx, c, c, discardLogger(), live, confirmed, "confirmed"))
			finished := load()
			require.True(t, finished.Status.Initialized && finished.Status.SelfInitialized)
			require.Equal(t, finished.Spec.Replicas, *resources(finished).Spec.Replicas)
			require.NoError(t, c.Get(ctx, cmKey, &preserved))
			require.Equal(t, marker.Data, preserved.Data)
			var result corev1.Secret
			err := c.Get(ctx, resultKey, &result)
			if name == retainedResult {
				require.NoError(t, err)
				require.Equal(t, retained.UID, result.UID)
				require.Equal(t, retained.ResourceVersion, result.ResourceVersion)
			} else {
				require.True(t, apierrors.IsNotFound(err))
			}
		})
	}
}

// None of the restart cases has a current standard result or operator JWT bootstrap.
type unexpectedBootstrapClient struct{ t *testing.T }

func (u unexpectedBootstrapClient) FactoryFor(string, []byte, string) raft.ClientFactory {
	u.t.Fatal("unexpected Raft client during self-init recovery")
	return nil
}

func createRegisteredBootstrapVoter(t *testing.T, c client.Client, sts *appsv1.StatefulSet) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: sts.Name + "-0", Namespace: sts.Namespace,
			Labels: sts.Spec.Template.Labels, Annotations: sts.Spec.Template.Annotations,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: testOpenBaoImage244}}},
	}
	pod.Labels[portopenbao.LabelInitialized] = testTrueString
	pod.Labels[portopenbao.LabelSealed] = testFalseString
	require.NoError(t, c.Create(ctx, pod))
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: constants.ContainerBao, Image: testOpenBaoImage244, Started: ptr.To(true),
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}
	require.NoError(t, c.Status().Update(ctx, pod))
	return pod
}

// Finish self-init after Bootstrap reads its input but before it can act on that read.
func TestSelfInitCompletionDuringPublication(t *testing.T) {
	base := newControllerClient(t)
	for _, tt := range []struct {
		name                      string
		disabled, absent, replace bool
	}{
		{name: "update"},
		{name: "delete", disabled: true},
		{name: "create", absent: true},
		{name: "replacement before delete", disabled: true, replace: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := createMinimalCluster(t, newTestNamespace(t), "bootstrap")
			cluster.Spec.SelfInit.OIDC = nil
			prepare := func(c client.Client, obj *api.OpenBaoCluster) error {
				_, err := bootstrap.NewManager(c, k8sScheme, "operator").PrepareWorkload(ctx, discardLogger(), obj)
				return err
			}
			if !tt.absent {
				require.NoError(t, prepare(base, cluster))
			}
			if tt.disabled {
				cluster.Spec.SelfInit = nil
			}
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster)}
			var marker corev1.ConfigMap
			stale := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(
					ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption,
				) error {
					err := c.Get(ctx, k, o, opts...)
					cm, ok := o.(*corev1.ConfigMap)
					if !ok || k != key || marker.UID != "" {
						return err
					}
					if tt.absent {
						require.True(t, apierrors.IsNotFound(err))
					} else {
						require.NoError(t, err)
						require.Contains(t, cm.Data[constants.OpenBaoConfigFileName], "initialize")
					}
					if tt.replace {
						require.NoError(t, base.Delete(ctx, cm.DeepCopy()))
					}
					finished := cluster.DeepCopy()
					finished.Status.SelfInitialized = true
					require.NoError(t, prepare(base, finished))
					require.NoError(t, base.Get(ctx, key, &marker))
					require.Equal(t, constants.CompletedSelfInitConfig, marker.Data[constants.OpenBaoConfigFileName])
					return err
				},
			})
			err := prepare(stale, cluster)
			require.NotEmpty(t, marker.UID)
			require.True(t, operatorerrors.IsTransient(err), "stale publication must retry: %v", err)
			if tt.absent {
				require.True(t, apierrors.IsAlreadyExists(err), "stale create: %v", err)
			} else {
				require.True(t, apierrors.IsConflict(err), "stale write: %v", err)
			}
			require.NoError(t, prepare(base, cluster))
			var got corev1.ConfigMap
			require.NoError(t, base.Get(ctx, key, &got))
			require.Equal(t, marker.UID, got.UID)
			require.Equal(t, marker.ResourceVersion, got.ResourceVersion)
			require.Equal(t, marker.Data, got.Data)
		})
	}
}
