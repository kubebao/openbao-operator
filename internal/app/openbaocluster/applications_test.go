package openbaocluster

import (
	"context"
	"testing"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type runtimeInitManagerStub struct{}

func (runtimeInitManagerStub) RecoverSelfInit(
	context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, initmanagerport.PublishedSelfInit,
) (recon.Result, error) {
	return recon.Result{}, nil
}

func (runtimeInitManagerStub) Reconcile(
	context.Context,
	logr.Logger,
	*openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	return recon.Result{}, nil
}

type runtimeRaftStub struct{ autopilotRuntimeStub }

func (*runtimeRaftStub) PrepareVoterStepDown(
	context.Context, *openbaov1alpha1.OpenBaoCluster, string,
) (portopenbao.LeaderStepDown, error) {
	return nil, nil
}

func (*runtimeRaftStub) RemoveVoterForScaleDown(
	context.Context,
	logr.Logger,
	*openbaov1alpha1.OpenBaoCluster,
	string,
	int32,
	int32,
	func(context.Context) error,
) (bool, error) {
	return false, nil
}

func (*runtimeRaftStub) RemoveReadReplicaForScaleDown(
	context.Context,
	logr.Logger,
	*openbaov1alpha1.OpenBaoCluster,
	string,
	int32,
	int32,
	func(context.Context) error,
) error {
	return nil
}

func (*runtimeRaftStub) ReadRaftConfiguration(
	context.Context,
	logr.Logger,
	*openbaov1alpha1.OpenBaoCluster,
) (*portopenbao.RaftConfigurationResponse, error) {
	return nil, nil
}

func (*runtimeRaftStub) ReadRaftAutopilotState(
	context.Context,
	logr.Logger,
	*openbaov1alpha1.OpenBaoCluster,
) (*portopenbao.RaftAutopilotStateResponse, error) {
	return nil, nil
}

func TestNewRuntimeApplicationsBuildsApplicationBoundary(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	applications := NewRuntimeApplications(RuntimeApplicationsConfig{
		Kubernetes: RuntimeKubernetesConfig{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    scheme,
		},
	})

	require.NotNil(t, applications)
	assert.False(t, applications.InitializationConfigured())
	first, second := applications.StartPass(), applications.StartPass()
	require.NotNil(t, first.config.Operations)
	require.NotNil(t, second.config.Operations)
	require.NotSame(t, first.config.Operations, second.config.Operations, "each pass must bind its own publication")
	for index, r := range first.config.WorkloadReconcilers {
		if infra, ok := r.(*infraReconciler); ok {
			require.Same(t, &first.next, infra.next)
			require.Same(t, &second.next, second.config.WorkloadReconcilers[index].(*infraReconciler).next)
			return
		}
	}
	t.Fatal("no workload publication reconciler")
}

func TestNewRuntimeApplicationsWiresExplicitRaftRuntime(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	raftRuntime := &runtimeRaftStub{}
	applications := NewRuntimeApplications(RuntimeApplicationsConfig{
		Kubernetes: RuntimeKubernetesConfig{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    scheme,
		},
		OpenBao: RuntimeOpenBaoConfig{
			InitManager: runtimeInitManagerStub{},
			Raft:        raftRuntime,
		},
	})

	require.Len(t, applications.config.WorkloadReconcilers, 8)
	require.IsType(t, replicaLimitReconciler{}, applications.config.WorkloadReconcilers[0])
	_, cleanupFirst := applications.config.WorkloadReconcilers[1].(*terminalPodCleanupReconciler)
	require.True(t, cleanupFirst)
	infra, ok := applications.config.WorkloadReconcilers[3].(*infraReconciler)
	require.True(t, ok)
	assert.Same(t, raftRuntime, infra.deps.ScaleDown.Runtime)
	assert.Same(t, raftRuntime, infra.deps.ScaleDown.ReadReplicaRuntime)
	maintenance, ok := applications.config.WorkloadReconcilers[6].(*autopilotAndResizeReconciler)
	require.True(t, ok)
	assert.Same(t, raftRuntime, maintenance.autopilot.autopilotRuntime)
	rollout, ok := applications.config.WorkloadReconcilers[7].(*voterRolloutReconciler)
	require.True(t, ok, "voter advancement must run after initialization and Autopilot repair")
	assert.NotNil(t, rollout.manager)
	resize, ok := maintenance.resize.(*storageResizeRestartReconciler)
	require.True(t, ok, "resize waits must allow Autopilot repair before the next health check")
	assert.Same(t, rollout.manager, resize.deps.RestartReadiness)
	assert.Same(t, raftRuntime, resize.deps.Leaders)
	assert.Same(t, raftRuntime, applications.config.StatusDependencies.MembershipRuntime)
	assert.True(t, applications.InitializationConfigured())
}

func TestApplicationsRequireConfiguredBoundary(t *testing.T) {
	ctx := context.Background()
	logger := logr.Discard()
	cluster := &openbaov1alpha1.OpenBaoCluster{}

	var applications *Applications
	_, err := applications.StartPass().ReconcileWorkload(ctx, logger, cluster.DeepCopy(), cluster, nil)
	assert.EqualError(t, err, "workload application client is required")
	_, err = applications.StartPass().ReconcileOperations(ctx, logger, cluster, nil)
	assert.EqualError(t, err, "operations are required")
	_, err = applications.GatherStatusState(ctx, logger, cluster)
	assert.EqualError(t, err, "status application is required")
	onlyPools := NewApplications(ApplicationsConfig{StatusDependencies: StatusDependencies{PoolReader: fake.NewClientBuilder().Build()}})
	_, err = onlyPools.GatherStatusState(ctx, logger, cluster)
	assert.EqualError(t, err, "status reader dependency is required")
	_, deletionErr1 := applications.HandleDeletion(ctx, logger, cluster)
	assert.EqualError(t, deletionErr1, "deletion application is required")
	assert.False(t, applications.InitializationConfigured())
}

func TestApplicationsReportsConfiguredInitialization(t *testing.T) {
	applications := NewApplications(ApplicationsConfig{InitializationConfigured: true})
	assert.True(t, applications.InitializationConfigured())
}

func TestRestoreHoldStopsManagement(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	app := NewApplications(ApplicationsConfig{
		Client:     fake.NewClientBuilder().WithScheme(scheme).Build(),
		Operations: &Operations{},
	})
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Annotations = map[string]string{constants.AnnotationRestoreHold: "operation"}
	// Unconfigured collaborators would fail if either management plane ran.
	_, err := app.StartPass().ReconcileWorkload(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
	require.NoError(t, err)
	_, err = app.StartPass().ReconcileOperations(t.Context(), logr.Discard(), cluster, nil)
	require.NoError(t, err)
	_, deletionErr2 := app.HandleDeletion(t.Context(), logr.Discard(), cluster)
	require.ErrorContains(t, deletionErr2, "held")
}

func TestTerminalPodCleanupRequiresUncachedReader(t *testing.T) {
	r := NewTerminalPodCleanupReconciler(nil, nil)
	result, err := r.Reconcile(t.Context(), logr.Discard(), &openbaov1alpha1.OpenBaoCluster{})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
}

func TestTerminalPodCleanupReadErrorsDoNotBlockWorkload(t *testing.T) {
	for _, readErr := range []error{
		apierrors.NewServiceUnavailable("Pod API unavailable"),
		apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil),
	} {
		t.Run(readErr.Error(), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "tenant", UID: "cluster-uid"},
				Spec:       openbaov1alpha1.OpenBaoClusterSpec{Profile: openbaov1alpha1.ProfileDevelopment},
			}
			reads := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster.DeepCopy()).
				WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						reads++
						return readErr
					},
					Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
						t.Fatal("cleanup must not delete after an incomplete authority read")
						return nil
					},
				}).Build()
			continued := false
			_, err := RunWorkloadReconcilers(t.Context(), c, c, logr.Discard(), cluster.DeepCopy(), cluster,
				[]SubReconciler{NewTerminalPodCleanupReconciler(c, c), workloadStepFunc(
					func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
						continued = true
						return recon.Result{}, nil
					})}, nil, nil, DefaultWorkloadResultPolicy())
			require.NoError(t, err)
			require.Equal(t, 1, reads)
			require.True(t, continued, "cleanup failure must not block later workload steps")
			require.Nil(t, cluster.Status.Workload.LastError)
		})
	}
}

func TestExcessiveReplicasStopBeforeAllocation(t *testing.T) {
	for want, spec := range map[string]openbaov1alpha1.OpenBaoClusterSpec{
		"spec.replicas is 1000":              {Replicas: 1000},
		"spec.readReplicas.replicas is 1000": {Replicas: 3, ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 1000}},
	} {
		scheme := runtime.NewScheme()
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
		cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "cluster"}, Spec: spec}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
		apps := NewRuntimeApplications(RuntimeApplicationsConfig{Kubernetes: RuntimeKubernetesConfig{Client: c, APIReader: c, Scheme: scheme}})
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))

		result, err := apps.StartPass().ReconcileWorkload(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
		require.NoError(t, err)
		require.Zero(t, result, "only a spec change can clear the error")
		require.Equal(t, constants.ReasonReplicaLimitExceeded, cluster.Status.Workload.LastError.Reason)
		require.Contains(t, cluster.Status.Workload.LastError.Message, want)
		secrets := &corev1.SecretList{}
		require.NoError(t, c.List(t.Context(), secrets))
		require.Empty(t, secrets.Items, "no certificate may name the requested Pods")
	}
}

func TestRuntimeVoterReleaseRechecksPause(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	observed := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "cluster", Generation: 1},
		Spec:       openbaov1alpha1.OpenBaoClusterSpec{Version: "2.7.2", Replicas: 1},
		Status:     openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.7.2"},
	}
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "openbao/openbao:2.7.2"}}}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "set", Generation: 1,
			Annotations:     map[string]string{constants.AnnotationClusterGeneration: "1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(observed, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: spec},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, CurrentRevision: "old", UpdateRevision: "new"},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-0", Namespace: "ns", UID: "pod",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: spec}
	pod.Labels = map[string]string{appsv1.StatefulSetRevisionLabel: "old"}
	digest, err := portworkload.TemplateFingerprint(portworkload.StoredTemplate(&sts.Spec.Template))
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = digest
	sts.Annotations[constants.AnnotationVoterRolloutPending] = digest
	live := observed.DeepCopy()
	live.Spec.Paused = true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts, pod, live).Build()
	apps := NewRuntimeApplications(RuntimeApplicationsConfig{
		Kubernetes: RuntimeKubernetesConfig{Client: c, APIReader: c, Scheme: scheme},
		OpenBao:    RuntimeOpenBaoConfig{InitManager: runtimeInitManagerStub{}, Raft: &runtimeRaftStub{}},
	})
	rollout := apps.config.WorkloadReconcilers[len(apps.config.WorkloadReconcilers)-1]
	for _, want := range []int32{1, 0} {
		_, err := rollout.Reconcile(t.Context(), logr.Discard(), observed)
		require.NoError(t, err)
		got := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), got))
		require.Equal(t, want == 0, got.Annotations[constants.AnnotationVoterReplacement] == string(pod.UID))
		if want == 1 {
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(observed), live))
			live.Spec.Paused = false
			require.NoError(t, c.Update(t.Context(), live))
		}
	}
}
