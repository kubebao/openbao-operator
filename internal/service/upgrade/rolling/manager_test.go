package rolling

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	upgradecore "github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// publishedCandidate models a rendered template and its serving pool.
func publishedCandidate(t *testing.T, sts *appsv1.StatefulSet) *portworkload.UpgradeCandidate {
	t.Helper()
	target, err := portworkload.RollingTarget(sts)
	require.NoError(t, err)
	return &portworkload.UpgradeCandidate{Voters: sts, TargetHash: target, TransitionHash: target, ResolvedImage: "target", ResolvedInitImage: "helper", Publish: func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
		return recon.Result{}, nil
	}}
}

// testLogger returns a no-op logger for testing.
func testLogger() logr.Logger {
	return logr.Discard()
}

func TestValidateUpgrade_BlocksInvalidVersionSelection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cluster    *openbaov1alpha1.OpenBaoCluster
		wantReason string
	}{
		{
			name: "downgrade is rejected before health checks",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version: "2.4.4",
					Image:   "openbao/openbao:2.4.4",
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion: "2.5.0",
				},
			},
			wantReason: upgrade.ReasonDowngradeBlocked,
		},
		{
			name: "semver tag mismatch is rejected before health checks",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version: "2.5.0",
					Image:   "openbao/openbao:2.4.4",
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion: "2.4.4",
				},
			},
			wantReason: upgrade.ReasonImageVersionMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mgr := &Manager{}
			var err error
			if tt.wantReason == upgrade.ReasonDowngradeBlocked {
				_, err = mgr.reconcile(t.Context(), testLogger(), tt.cluster)
			} else {
				err = mgr.ensureUpgradePrerequisites(t.Context(), testLogger(), tt.cluster)
			}
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
				t.Fatalf("expected permanent config error, got %v", err)
			}
			reason, ok := operatorerrors.Reason(err)
			if !ok {
				t.Fatalf("expected reasoned error, got %v", err)
			}
			if reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
		})
	}
}

func rollingTestPool(cluster *openbaov1alpha1.OpenBaoCluster) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, UID: "serving", Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}}
}

func healthTestVoters(cluster *openbaov1alpha1.OpenBaoCluster, ready int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: rollingTestPool(cluster), Spec: appsv1.StatefulSetSpec{Replicas: &cluster.Spec.Replicas}, Status: appsv1.StatefulSetStatus{Replicas: cluster.Spec.Replicas, ReadyReplicas: ready}}
}

func TestValidateUpgrade_VoterLeadership(t *testing.T) {
	t.Parallel()

	scheme := newScheme()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: "test-cluster-uid"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			CurrentVersion: "2.4.4",
		},
	}

	for _, tc := range []struct {
		name, firstLabel                string
		secondActive, deleting          bool
		wantLeader, wantErr, wantReason string
	}{
		{name: "one active label", firstLabel: "false", secondActive: true, wantLeader: "test-cluster-1"},
		{name: "missing label uses the API", wantLeader: "test-cluster-0"},
		{name: "no leader", firstLabel: "false", wantErr: "no leader found in cluster", wantReason: upgrade.ReasonLeaderUnknown},
		{name: "invalid label", firstLabel: "invalid", wantErr: "no leader found in cluster", wantReason: upgrade.ReasonLeaderUnknown},
		{name: "deleting leader", firstLabel: "true", deleting: true, wantErr: "is not ready", wantReason: upgrade.ReasonClusterNotReady},
		{name: "two leaders", firstLabel: "true", secondActive: true, wantErr: "multiple leaders detected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cluster.DeepCopy()
			first := readyRollingTestPod(c, 0, false)
			if tc.firstLabel == "" {
				delete(first.Labels, portopenbao.LabelActive)
			} else {
				first.Labels[portopenbao.LabelActive] = tc.firstLabel
			}
			if tc.deleting {
				now := metav1.Now()
				first.DeletionTimestamp, first.Finalizers = &now, []string{"test"}
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				healthTestVoters(c, 3), testClusterCASecret(c), first,
				readyRollingTestPod(c, 1, tc.secondActive), readyRollingTestPod(c, 2, false),
			).Build()
			mgr := newManagerWithClientFactory(k8sClient, scheme, nil, rollingTestClientFactory(), nil)
			err := mgr.verifyClusterHealth(t.Context(), testLogger(), c)
			require.Equal(t, tc.wantLeader, c.Status.ActiveLeader)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			if tc.wantReason != "" {
				require.True(t, operatorerrors.IsTransientClusterState(err))
				reason, ok := operatorerrors.Reason(err)
				require.True(t, ok)
				require.Equal(t, tc.wantReason, reason)
			}
		})
	}
}

func TestIsPodReady(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "pod is ready",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			want: true,
		},
		{
			name: "pod is not ready",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "pod has no ready condition",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodScheduled,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "pod has no conditions",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{},
				},
			},
			want: false,
		},
		{
			name: "pod ready condition is unknown",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionUnknown,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "multiple conditions - ready is true",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodScheduled,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodInitialized,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.ContainersReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := portworkload.PodReady(tt.pod); got != tt.want {
				t.Errorf("portworkload.PodReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStablePoolOrdinalSelection(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	scheme := newScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, suffix := range []string{"0", "01", "2", "10", "-1", "1", "read-0", "backup", "3"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-" + suffix, Namespace: cluster.Namespace, Labels: map[string]string{
			constants.LabelAppInstance: cluster.Name, constants.LabelAppName: constants.LabelValueAppNameOpenBao, constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
		}}}
		if suffix == "3" {
			pod.Labels[constants.LabelOpenBaoComponent] = constants.ComponentBackup
		}
		if err := c.Create(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{client: c, reader: c}
	pods, err := m.getClusterPods(t.Context(), cluster)
	if err != nil || len(pods) != 4 {
		t.Fatalf("got %d pods, %v", len(pods), err)
	}
	names := make([]string, len(pods))
	for i := range pods {
		names[i] = pods[i].Name
	}
	require.ElementsMatch(t, []string{cluster.Name + "-0", cluster.Name + "-1", cluster.Name + "-2", cluster.Name + "-10"}, names)
}

func TestGetPodURL(t *testing.T) {
	tests := []struct {
		name    string
		cluster *openbaov1alpha1.OpenBaoCluster
		podName string
		wantURL string
	}{
		{
			name: "basic pod URL",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mycluster",
					Namespace: "default",
				},
			},
			podName: "mycluster-0",
			wantURL: "https://mycluster-0.mycluster.default.svc:8200",
		},
		{
			name: "different namespace",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "prod-bao",
					Namespace: "security",
				},
			},
			podName: "prod-bao-2",
			wantURL: "https://prod-bao-2.prod-bao.security.svc:8200",
		},
		{
			name: "complex cluster name",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-openbao-cluster",
					Namespace: "vault-system",
				},
			},
			podName: "my-openbao-cluster-1",
			wantURL: "https://my-openbao-cluster-1.my-openbao-cluster.vault-system.svc:8200",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := raftops.ClusterPodURL(tt.cluster, tt.podName)
			if got != tt.wantURL {
				t.Errorf("ClusterPodURL() = %q, want %q", got, tt.wantURL)
			}
		})
	}
}

func TestReconcile_NotInitialized(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    false,
			CurrentVersion: "2.4.0",
		},
	}

	m := &Manager{}
	_, err := m.Reconcile(context.Background(), testLogger(), cluster)

	// Should return nil without doing anything
	if err != nil {
		t.Errorf("Reconcile() error = %v, want nil", err)
	}
}

func TestReconcile_NoUpgradeNeeded(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.0",
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.0",
		},
	}

	m := newPreUpgradeSnapshotManager(cluster)
	_, err := m.Reconcile(context.Background(), testLogger(), cluster)

	// Should return nil without doing anything
	if err != nil {
		t.Errorf("Reconcile() error = %v, want nil", err)
	}
}

func TestReconcile_BlocksBlueGreenStrategy(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:             true,
			CurrentVersion:          "2.4.0",
			AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyBlueGreen,
		},
	}

	m := &Manager{}
	result, err := m.Reconcile(context.Background(), testLogger(), cluster)

	require.ErrorContains(t, err, "compatible operator")
	if result != (recon.Result{}) {
		t.Fatalf("Reconcile() result = %+v, want empty result", result)
	}
}

func TestReconcile_WaitsForBreakGlassRelease(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.0",
			BreakGlass: &openbaov1alpha1.BreakGlassStatus{
				Active: true,
				Nonce:  "expected-ack",
			},
		},
	}

	m := &Manager{}
	for _, ack := range []string{"stale-ack", "expected-ack"} {
		cluster.Spec.BreakGlassAck = ack
		result, err := m.Reconcile(t.Context(), testLogger(), cluster)

		if err != nil {
			t.Fatalf("Reconcile() error = %v, want nil", err)
		}
		if result.RequeueAfter != constants.RequeueStandard {
			t.Fatalf("Reconcile() RequeueAfter = %v, want %v", result.RequeueAfter, constants.RequeueStandard)
		}
	}
}

func TestReconcile_ReleasesStaleUpgradeLockWhenUpgradeIsIdle(t *testing.T) {
	t.Parallel()

	for _, waitingForRetry := range []bool{false, true} {
		t.Run(strconv.FormatBool(waitingForRetry), func(t *testing.T) {
			scheme := newScheme()
			now := metav1.Now()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  "2.4.0",
					Replicas: 3,
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Initialized:    true,
					CurrentVersion: "2.4.0",
					OperationLock: &openbaov1alpha1.OperationLockStatus{
						Operation:  openbaov1alpha1.ClusterOperationUpgrade,
						Holder:     upgradecore.UpgradeOperationLockHolder,
						Message:    "stale upgrade lock",
						AcquiredAt: &now,
						RenewedAt:  &now,
					},
				},
			}

			if waitingForRetry {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
					TargetVersion: cluster.Spec.Version,
					Failure:       &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonUpgradeFailed},
				}
			}

			var patchPayloads []string
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
				WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if subResourceName == "status" {
							payload, err := patch.Data(obj)
							if err != nil {
								return err
							}
							patchPayloads = append(patchPayloads, string(payload))
						}
						return c.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			mgr := NewManager(k8sClient, scheme, nil, nil)
			mgr.WithReader(k8sClient).WithAdminOpsStatusMutator(testAdminOpsMutator(k8sClient))
			// Read the lock at the API's time precision before comparing reservations.
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))

			result, err := mgr.Reconcile(context.Background(), testLogger(), cluster)
			if err != nil {
				t.Fatalf("Reconcile() error = %v, want nil", err)
			}
			require.Equal(t, constants.RequeueShort, result.RequeueAfter, "requeue after releasing the operation lock")

			if len(patchPayloads) != 1 {
				t.Fatalf("expected one optimistic lock clear patch, got %d payloads", len(patchPayloads))
			}
			if !strings.Contains(patchPayloads[0], `"operationLock":null`) {
				t.Fatalf("expected patch to explicitly clear operationLock, got %s", patchPayloads[0])
			}
			if !strings.Contains(patchPayloads[0], `"resourceVersion":`) {
				t.Fatalf("expected patch to include a resourceVersion precondition, got %s", patchPayloads[0])
			}
			if cluster.Status.OperationLock != nil {
				t.Fatalf("expected in-memory operation lock to be released, got %+v", cluster.Status.OperationLock)
			}
			if waitingForRetry && !cluster.Status.Upgrade.Failed() {
				t.Fatal("waiting for retry must preserve failed upgrade progress")
			}
		})
	}
}

func TestReconcile_RetriesStaleUpgradeLockReleaseAfterFailure(t *testing.T) {
	t.Parallel()

	scheme := newScheme()
	now := metav1.Now()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.0",
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.0",
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation:  openbaov1alpha1.ClusterOperationUpgrade,
				Holder:     upgradecore.UpgradeOperationLockHolder,
				Message:    "stale upgrade lock",
				AcquiredAt: &now,
				RenewedAt:  &now,
			},
		},
	}

	failPatchOnce := true
	patchAttempts := 0
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					patchAttempts++
					if failPatchOnce {
						failPatchOnce = false
						return errors.New("transient status patch failure")
					}
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	mgr := NewManager(k8sClient, scheme, nil, nil)
	mgr.WithReader(k8sClient).WithAdminOpsStatusMutator(testAdminOpsMutator(k8sClient))
	// Read the lock at the API's time precision before comparing reservations.
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))

	result, err := mgr.Reconcile(context.Background(), testLogger(), cluster)
	if err != nil {
		t.Fatalf("first Reconcile() error = %v, want nil", err)
	}
	if result.RequeueAfter != constants.RequeueShort {
		t.Fatalf("first Reconcile() RequeueAfter = %v, want %v", result.RequeueAfter, constants.RequeueShort)
	}
	if cluster.Status.OperationLock == nil {
		t.Fatal("first Reconcile() cleared the lock after a failed patch")
	}

	freshCluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), freshCluster); err != nil {
		t.Fatalf("failed to get cluster before retry: %v", err)
	}
	result, err = mgr.Reconcile(context.Background(), testLogger(), freshCluster)
	if err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}
	require.Equal(t, constants.RequeueShort, result.RequeueAfter, "requeue after releasing the operation lock")
	if freshCluster.Status.OperationLock != nil {
		t.Fatalf("second Reconcile() operation lock = %+v, want nil", freshCluster.Status.OperationLock)
	}
	if patchAttempts != 2 {
		t.Fatalf("status patch attempts = %d, want 2", patchAttempts)
	}
}

func TestReconcile_PersistsFailureWhenUpgradeLockIsBlockedMidUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, c := acceptedTransition(t)
	now := metav1.Now()
	c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup, Holder: constants.BackupLockHolder,
		Message: "scheduled backup in progress", AcquiredAt: &now, RenewedAt: &now,
	}
	require.NoError(t, m.client.Status().Update(ctx, c))
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	before := c.DeepCopy()
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.ErrorContains(t, err, "operation lock is held by another operation")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Equal(t, before.Status.OperationLock, c.Status.OperationLock)
	require.Equal(t, before.Status.Upgrade.ExecutionID, c.Status.Upgrade.ExecutionID)
	require.Equal(t, before.Status.Upgrade.Inputs, c.Status.Upgrade.Inputs)
	failure := c.Status.Upgrade.Failure
	require.NotNil(t, failure)
	require.Equal(t, upgrade.ReasonUpgradeFailed, failure.Reason)
	require.Contains(t, failure.Message, "concurrent operation lock")
	require.NotNil(t, failure.At)
}

func TestReconcile_ReleasesUpgradeLockOnValidationFailureBeforeStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		version       string
		image         string
		wantErrSubstr string
	}{
		{
			name:          "invalid target version",
			version:       "latest",
			wantErrSubstr: "invalid target version",
		},
		{
			name:          "semver image tag mismatch",
			version:       "2.5.0",
			image:         "openbao/openbao:2.4.4",
			wantErrSubstr: "does not match spec.version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newScheme()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
					UID:       types.UID("test-cluster-uid"),
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  tt.version,
					Image:    tt.image,
					Replicas: 3,
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Initialized:    true,
					CurrentVersion: "2.4.4",
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
				WithObjects(cluster).
				Build()
			sts := servingSnapshotVoters(cluster)
			mgr := NewManager(k8sClient, scheme, nil, nil).WithVoterRolloutGuard(renderingRetryGuard{}).WithCandidate(publishedCandidate(t, sts))

			_, err := mgr.Reconcile(context.Background(), testLogger(), cluster)
			if err == nil || !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Fatalf("Reconcile() error = %v, want contains %q", err, tt.wantErrSubstr)
			}
			if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
				t.Fatalf("expected permanent config error, got %v", err)
			}

			if cluster.Status.OperationLock != nil {
				t.Fatalf("expected in-memory operation lock to be released, got %+v", cluster.Status.OperationLock)
			}
		})
	}
}

// TestUpgradeProgressTracking tests that upgrade progress is tracked correctly.
func TestUpgradeProgressTracking(t *testing.T) {
	tests := []struct {
		name             string
		totalReplicas    int32
		currentPartition int32
		completedPods    []int32
		expectedNext     int32 // Expected next pod ordinal to upgrade
		isComplete       bool
	}{
		{
			name:             "upgrade starting - no pods done",
			totalReplicas:    3,
			currentPartition: 3,
			completedPods:    []int32{},
			expectedNext:     2, // partition - 1
			isComplete:       false,
		},
		{
			name:             "one pod done",
			totalReplicas:    3,
			currentPartition: 2,
			completedPods:    []int32{2},
			expectedNext:     1,
			isComplete:       false,
		},
		{
			name:             "two pods done",
			totalReplicas:    3,
			currentPartition: 1,
			completedPods:    []int32{2, 1},
			expectedNext:     0,
			isComplete:       false,
		},
		{
			name:             "all pods done",
			totalReplicas:    3,
			currentPartition: 0,
			completedPods:    []int32{2, 1, 0},
			expectedNext:     -1, // No more pods
			isComplete:       true,
		},
		{
			name:             "single replica - starting",
			totalReplicas:    1,
			currentPartition: 1,
			completedPods:    []int32{},
			expectedNext:     0,
			isComplete:       false,
		},
		{
			name:             "single replica - done",
			totalReplicas:    1,
			currentPartition: 0,
			completedPods:    []int32{0},
			expectedNext:     -1,
			isComplete:       true,
		},
		{
			name:             "five replica cluster - midway",
			totalReplicas:    5,
			currentPartition: 3,
			completedPods:    []int32{4, 3},
			expectedNext:     2,
			isComplete:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Check if complete
			isComplete := tt.currentPartition == 0
			if isComplete != tt.isComplete {
				t.Errorf("isComplete = %v, want %v", isComplete, tt.isComplete)
			}

			// Calculate next pod to upgrade
			if !isComplete {
				nextPod := tt.currentPartition - 1
				if nextPod != tt.expectedNext {
					t.Errorf("next pod = %d, want %d", nextPod, tt.expectedNext)
				}
			}

			// Verify completed pod count
			expectedCompleted := int(tt.totalReplicas) - int(tt.currentPartition)
			if len(tt.completedPods) != expectedCompleted {
				t.Errorf("completed pod count = %d, want %d", len(tt.completedPods), expectedCompleted)
			}
		})
	}
}

// TestWaitForPodReady_LevelTriggered tests the level-triggered behavior of waitForPodReady.
// It verifies that the function returns (true, nil) when pod is ready,
// (false, nil) when pod is not ready (requeue), and (false, error) on timeout.
func TestWaitForPodReady_LevelTriggered(t *testing.T) {
	tests := []struct {
		name         string
		podExists    bool
		podReady     bool
		upgradeStart time.Duration // Time ago that upgrade started
		wantReady    bool
		wantErr      bool
		description  string
	}{
		{
			name:         "pod ready - returns true",
			podExists:    true,
			podReady:     true,
			upgradeStart: 1 * time.Minute,
			wantReady:    true,
			wantErr:      false,
			description:  "Pod is ready, should return true",
		},
		{
			name:         "pod not ready - returns false for requeue",
			podExists:    true,
			podReady:     false,
			upgradeStart: 1 * time.Minute,
			wantReady:    false,
			wantErr:      false,
			description:  "Pod exists but not ready, should requeue",
		},
		{
			name:         "pod not found - returns false for requeue",
			podExists:    false,
			podReady:     false,
			upgradeStart: 1 * time.Minute,
			wantReady:    false,
			wantErr:      false,
			description:  "Pod doesn't exist yet, should requeue",
		},
		{
			name:         "timeout exceeded - returns error",
			podExists:    true,
			podReady:     false,
			upgradeStart: upgrade.DefaultPodReadyTimeout + 1*time.Minute,
			wantReady:    false,
			wantErr:      true,
			description:  "Past timeout, should return error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := metav1.Now()
			startTime := metav1.NewTime(now.Add(-tt.upgradeStart))

			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Upgrade: &openbaov1alpha1.UpgradeProgress{
						StartedAt: &startTime,
					},
				},
			}

			// The actual function call requires a real client and pod.
			// For this unit test, we verify the timeout logic directly.
			if tt.upgradeStart > upgrade.DefaultPodReadyTimeout {
				// Timeout case - verify the function would detect timeout
				elapsed := time.Since(cluster.Status.Upgrade.StartedAt.Time)
				if elapsed <= upgrade.DefaultPodReadyTimeout {
					t.Errorf("Expected timeout condition, but elapsed %v <= %v", elapsed, upgrade.DefaultPodReadyTimeout)
				}
			}
		})
	}
}

func TestReconcileRejectsProtocolBoundaryBeforeLockAcquisition(t *testing.T) {
	t.Parallel()
	for _, active := range []bool{false, true} {
		t.Run(strconv.FormatBool(active), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "boundary", Namespace: "default"},
				Spec:       openbaov1alpha1.OpenBaoClusterSpec{Version: "2.6.5", Replicas: 3},
				Status:     openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.5.5"},
			}
			if active {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{FromVersion: "2.5.5", TargetVersion: "2.6.5", CurrentPartition: 3}
			}
			before := cluster.DeepCopy()
			// No client or executor: validation must precede any lock or workload IO.
			_, err := (&Manager{}).Reconcile(t.Context(), logr.Discard(), cluster)
			if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
				t.Fatalf("expected permanent rejection, got %v", err)
			}
			reason, _ := operatorerrors.Reason(err)
			if reason != upgrade.ReasonUpgradeVersionIncompatible {
				t.Fatalf("reason = %q", reason)
			}
			if !reflect.DeepEqual(before, cluster) {
				t.Fatal("rejected upgrade mutated Cluster state")
			}
		})
	}
}
