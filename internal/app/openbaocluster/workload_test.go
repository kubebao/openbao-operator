package openbaocluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"

	"github.com/go-logr/logr"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

type autopilotRuntimeStub struct {
	reconcileFunc func(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, desired portopenbao.AutopilotConfig) error
}

func TestServiceIPFamilyChangeWaitsForConfigurationCorrection(t *testing.T) {
	result, handled := workloadResultForError(errors.New("primary IP family change"),
		&openbaov1alpha1.ControllerErrorStatus{Reason: constants.ReasonServiceIPFamilyChangeNotSupported},
		DefaultWorkloadResultPolicy())
	require.True(t, handled)
	require.Zero(t, result.RequeueAfter)
}

// Deleting the held StatefulSet is not a spec change, and without ownership watches nothing
// else would wake the reconcile that recreates it.
func TestAzureWorkloadIdentityRecreateRequeuesForUserAction(t *testing.T) {
	policy := DefaultWorkloadResultPolicy()
	result, handled := workloadResultForError(errors.New("recreate required"),
		&openbaov1alpha1.ControllerErrorStatus{Reason: constants.ReasonAzureWorkloadIdentityStatefulSetRecreateRequired},
		policy)
	require.True(t, handled)
	require.Equal(t, policy.RequeueShort, result.RequeueAfter)
}

func (s autopilotRuntimeStub) ReconcileAutopilotConfig(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, desired portopenbao.AutopilotConfig) error {
	if s.reconcileFunc != nil {
		return s.reconcileFunc(ctx, logger, cluster, desired)
	}
	return nil
}

type readerStub struct {
	getFunc func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
}

func (s readerStub) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if s.getFunc != nil {
		return s.getFunc(ctx, key, obj, opts...)
	}
	return nil
}

func (s readerStub) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

func TestAutopilotConfigReconciler_ReportsConfigurationRejections(t *testing.T) {
	failure := portopenbao.NewAPIError("autopilot config request failed", 400,
		[]byte(`{"errors":["min_quorum must be at least 3"]}`))
	for _, tt := range []struct {
		name      string
		err       error
		wantError bool
	}{
		{name: "configuration rejected", err: operatorerrors.WrapPermanentConfig(failure), wantError: true},
		{name: "transient connection", err: operatorerrors.WrapTransientConnection(errors.New("connection refused"))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := logr.FromSlogHandler(slog.NewJSONHandler(&output, nil))
			cluster := autopilotTestCluster()
			reconciler := &autopilotConfigReconciler{
				statefulSetReader: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(autopilotPool(cluster, "", 1)).Build(),
				autopilotRuntime: autopilotRuntimeStub{
					reconcileFunc: func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, portopenbao.AutopilotConfig) error {
						return tt.err
					},
				},
				requeueShort: 5 * time.Second,
			}
			result, err := reconciler.Reconcile(t.Context(), logger, cluster)
			require.NoError(t, err)
			if tt.wantError {
				var entry struct {
					Level string `json:"level"`
				}
				require.NoError(t, json.Unmarshal(output.Bytes(), &entry))
				require.Equal(t, "ERROR", entry.Level, "configuration rejections must use error logging")
				require.Contains(t, output.String(), "min_quorum must be at least 3")
				require.Zero(t, result.RequeueAfter)
			} else {
				require.Zero(t, output.Len())
				require.Equal(t, 5*time.Second, result.RequeueAfter)
			}
		})
	}
}

func autopilotPool(c *openbaov1alpha1.OpenBaoCluster, revision string, replicas int32) *appsv1.StatefulSet {
	name := c.Name
	if revision != "" {
		name += "-" + revision
	}
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: c.Namespace, UID: "pool",
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
	}}
	set.Spec.ServiceName = c.Name
	set.Spec.Replicas = &replicas
	if revision != "" {
		set.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: revision}
	}
	return set
}

func autopilotTestCluster() *openbaov1alpha1.OpenBaoCluster {
	c := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "tenant", UID: "c1"}}
	c.Spec.Replicas = 1
	c.Status.Initialized = true
	return c
}

func TestAutopilotFollowsPromotedVoters(t *testing.T) {
	for _, test := range []struct {
		name     string
		revision string
		legacy   bool
		alter    func(*appsv1.StatefulSet)
		wait     bool
	}{
		{name: "original", revision: ""},
		{name: "revisioned", revision: "blue"},
		{name: "recorded cutover", revision: "green"},
		{name: "unverified handoff", revision: "green", legacy: true, wait: true},
		{name: "missing serving workload", revision: "green", wait: true},
		{name: "other cluster", revision: "green", alter: func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "successor-cluster-uid" }, wait: true},
		{name: "unknown population", revision: "green", alter: func(s *appsv1.StatefulSet) { s.Spec.Replicas = nil }, wait: true},
		{name: "replacement", revision: "green", alter: func(s *appsv1.StatefulSet) { s.UID = "replaced" }, wait: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := autopilotTestCluster()
			actual := int32(2)
			if test.revision != "" {
				c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: test.revision, Phase: openbaov1alpha1.PhaseIdle}
				if !test.legacy {
					c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: test.revision})
					c.Status.EnsureInstallation().Voters = &openbaov1alpha1.InstalledPool{StatefulSetUID: "pool"}
				}
			}
			if test.revision == "green" {
				c.Spec.Replicas, actual = 3, 5
			}
			requested := c.Spec.Replicas
			reader := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme)
			if !test.wait || test.alter != nil {
				set := autopilotPool(c, test.revision, actual)
				if test.alter != nil {
					test.alter(set)
				}
				reader.WithObjects(set)
			}
			var quorum int
			reconciler := autopilotConfigReconciler{
				statefulSetReader: reader.Build(), requeueShort: time.Second,
				autopilotRuntime: autopilotRuntimeStub{reconcileFunc: func(_ context.Context, _ logr.Logger, observed *openbaov1alpha1.OpenBaoCluster, desired portopenbao.AutopilotConfig) error {
					require.Same(t, c, observed)
					quorum = desired.MinQuorum
					return nil
				}},
			}
			result, err := reconciler.Reconcile(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Equal(t, requested, c.Spec.Replicas)
			if test.wait {
				require.Zero(t, quorum)
				require.Positive(t, result.RequeueAfter)
				return
			}
			require.Zero(t, result.RequeueAfter)
			require.Equal(t, int(actual), quorum)
		})
	}
}

func TestAutopilotConfigReconciler_Reconcile_RequeuesWhenStatefulSetReadFails(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "openbaocluster-demo",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 1,
		},
	}

	runtimeCalled := false
	reconciler := &autopilotConfigReconciler{
		autopilotRuntime: autopilotRuntimeStub{
			reconcileFunc: func(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, _ portopenbao.AutopilotConfig) error {
				runtimeCalled = true
				return nil
			},
		},
		statefulSetReader: readerStub{
			getFunc: func(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("boom")
			},
		},
		requeueShort: 5 * time.Second,
	}

	result, err := reconciler.Reconcile(context.Background(), logr.Discard(), cluster)
	assert.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)
	assert.False(t, runtimeCalled)
}

func TestPolicyFailureStillRunsAutopilot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	cluster := autopilotTestCluster()
	cluster.Spec.ReconcilePolicies, cluster.Status.Initialized = true, true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(cluster).WithReturnManagedFields().Build()
	attempts, autopilotCalls := 0, 0
	recorder := events.NewFakeRecorder(10)
	manager := &configuration.PolicyManager{ClientFor: func(context.Context, *openbaov1alpha1.OpenBaoCluster) (portopenbao.PolicyClient, error) {
		attempts++
		return nil, portopenbao.NewAPIError("login", 403, nil)
	}}
	app := NewApplications(ApplicationsConfig{
		Client: c, PolicyReconciler: &policyConfigReconciler{manager: manager, recorder: recorder}, WorkloadPolicy: DefaultWorkloadResultPolicy(),
		WorkloadReconcilers: []SubReconciler{
			&autopilotConfigReconciler{statefulSetReader: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(autopilotPool(cluster, "", 1)).Build(), autopilotRuntime: autopilotRuntimeStub{
				reconcileFunc: func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, portopenbao.AutopilotConfig) error {
					autopilotCalls++
					return nil
				},
			}},
		},
	})
	for range 2 {
		result, err := app.StartPass().ReconcileWorkload(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
		require.NoError(t, err)
		require.Greater(t, result.RequeueAfter, 4*time.Minute)
		require.Equal(t, "PolicyReconciliationFailed", cluster.Status.Workload.PolicyReconciliation.LastError.Reason)
		require.Nil(t, cluster.Status.Workload.LastError)
	}
	require.Len(t, recorder.Events, 1, "one warning on the failure transition, not on cooldown polls")
	require.Equal(t, 2, autopilotCalls)
	require.Equal(t, 1, attempts, "neither the second stage nor an unrelated reconcile bypasses cooldown")
}

type workloadStepFunc func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)

func (f workloadStepFunc) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	return f(ctx, logger, cluster)
}

func TestPolicyCheckFollowsWorkloadAttempt(t *testing.T) {
	const outcomeDisabled = "disabled"
	const outcomeRequeue = "requeue"
	for _, outcome := range []string{"complete", outcomeRequeue, "error", outcomeDisabled} {
		t.Run(outcome, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
			cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "ordering", Namespace: "test"}}
			cluster.Spec.ReconcilePolicies = outcome != outcomeDisabled
			cluster.Status.Initialized = true
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).WithReturnManagedFields().Build()
			original := cluster.DeepCopy()
			cluster.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "Previous"}}
			require.NoError(t, PatchWorkloadOwnedFields(t.Context(), c, c, logr.Discard(), original, cluster, "test-setup"))
			var calls []string
			manager := &configuration.PolicyManager{ClientFor: func(context.Context, *openbaov1alpha1.OpenBaoCluster) (portopenbao.PolicyClient, error) {
				require.Equal(t, []string{"infrastructure"}, calls, "infrastructure runs before an unavailable policy endpoint can delay it")
				calls = append(calls, "policy")
				return nil, portopenbao.NewAPIError("unavailable", 503, nil)
			}}
			app := NewApplications(ApplicationsConfig{Client: c, PolicyReconciler: manager, WorkloadPolicy: DefaultWorkloadResultPolicy(),
				WorkloadReconcilers: []SubReconciler{workloadStepFunc(func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
					calls = append(calls, "infrastructure")
					switch outcome {
					case outcomeRequeue, outcomeDisabled:
						return recon.Result{RequeueAfter: time.Second}, nil
					case "error":
						return recon.Result{}, errors.New("infrastructure failed")
					default:
						return recon.Result{}, nil
					}
				})},
			})
			_, err := app.StartPass().ReconcileWorkload(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
			if outcome == "error" {
				require.ErrorContains(t, err, "infrastructure failed")
			} else {
				require.NoError(t, err)
			}
			if outcome == outcomeDisabled {
				require.Equal(t, []string{"infrastructure"}, calls)
			} else {
				require.Equal(t, []string{"infrastructure", "policy"}, calls)
			}
			if outcome == outcomeRequeue || outcome == outcomeDisabled {
				require.Equal(t, "Previous", cluster.Status.Workload.LastError.Reason, "preserve pre-feature error handling")
			}
			persisted := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), persisted))
			if outcome != outcomeDisabled {
				require.Equal(t, "PolicyReconciliationFailed", persisted.Status.Workload.PolicyReconciliation.LastError.Reason)
				require.NotNil(t, persisted.Status.Workload.PolicyReconciliation.RetryAfter)
			}
			if outcome == outcomeRequeue || outcome == outcomeDisabled {
				require.Equal(t, "Previous", persisted.Status.Workload.LastError.Reason)
			}
			if outcome == "complete" {
				require.Nil(t, persisted.Status.Workload.LastError, "a completed pass must clear the corrected error")
			}
		})
	}
}
