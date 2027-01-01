package rolling

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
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

func TestReconcileWaitsForLockBeforeUpgradeStarts(t *testing.T) {
	t.Parallel()
	observed := newPreUpgradeSnapshotCluster()
	live := observed.DeepCopy()
	live.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup, Holder: constants.BackupLockHolder,
	}
	sts := servingSnapshotVoters(live)
	m := readySnapshotManager(live, sts).WithCandidate(publishedCandidate(t, sts))
	recorder := events.NewFakeRecorder(2)
	m.recorder = recorder

	result, err := m.Reconcile(t.Context(), testLogger(), observed)
	require.NoError(t, err)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
	expectEventContains(t, recorder, corev1.EventTypeWarning, upgrade.ReasonOperationLockBlocked)
	stored := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(live), stored))
	require.Equal(t, live.Status.OperationLock, stored.Status.OperationLock)
	require.Nil(t, stored.Status.Upgrade)
	require.Nil(t, stored.Status.RollingPreparation())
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

func TestReconcileRejectsVersionBeforeLockAcquisition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, version, reason, detail string
		legacy                        bool
	}{
		{name: "invalid target", version: "latest", reason: upgrade.ReasonInvalidVersion, detail: "invalid target version"},
		{name: "downgrade", version: "2.4.4", reason: upgrade.ReasonDowngradeBlocked},
		{name: "protocol boundary", version: "2.6.5", reason: upgrade.ReasonUpgradeVersionIncompatible},
		{name: "unstarted legacy progress at protocol boundary", version: "2.6.5", reason: upgrade.ReasonUpgradeVersionIncompatible, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "boundary", Namespace: "default"},
				Spec:       openbaov1alpha1.OpenBaoClusterSpec{Version: tc.version, Image: "openbao/openbao:2.5.5", Replicas: 3},
				Status:     openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.5.5"},
			}
			if tc.legacy {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{FromVersion: "2.5.5", TargetVersion: tc.version, CurrentPartition: 3}
			}
			before := cluster.DeepCopy()
			// Version policy precedes the mismatched image, lock and health checks.
			_, err := (&Manager{}).Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
			reason, ok := operatorerrors.Reason(err)
			require.True(t, ok)
			require.Equal(t, tc.reason, reason)
			if tc.detail != "" {
				require.ErrorContains(t, err, tc.detail)
			}
			require.Equal(t, before, cluster)
		})
	}
}

func TestReconcileRejectsIncompatibleAcceptedTargetDespiteQueuedVersion(t *testing.T) {
	t.Parallel()
	c := newPreUpgradeSnapshotCluster()
	c.Spec.Upgrade.PreUpgradeSnapshot = false
	c.Spec.Version = "2.6.5"
	m := &Manager{candidate: publishedCandidate(t, servingSnapshotVoters(c))}
	in, err := m.transitionInputs(c)
	require.NoError(t, err)
	p := upgradecore.NewUpgradeProgress(c.Status.CurrentVersion, c.Spec.Version, c.Spec.Replicas)
	p.ExecutionID, p.Inputs = "ondelete.accepted", in
	c.Status.Upgrade = p
	c.Spec.Version = queuedVersion
	before := c.DeepCopy()

	_, err = m.Reconcile(t.Context(), testLogger(), c)
	require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
	reason, ok := operatorerrors.Reason(err)
	require.True(t, ok)
	require.Equal(t, upgrade.ReasonUpgradeVersionIncompatible, reason)
	require.ErrorContains(t, err, "2.6.5")
	require.Equal(t, before, c)
}

func TestReconcileReleasesUpgradeLockOnImageMismatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Spec.Image = "openbao/openbao:2.4.3"
	scheme := newScheme()
	var locks []*openbaov1alpha1.OperationLockStatus
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				require.Equal(t, "status", name)
				if err := c.Status().Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				live := &openbaov1alpha1.OpenBaoCluster{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), live))
				require.Equal(t, cluster.UID, live.UID)
				locks = append(locks, live.Status.OperationLock)
				return nil
			},
		}).Build()
	sts := servingSnapshotVoters(cluster)
	m := NewManager(c, scheme, nil, nil).WithVoterRolloutGuard(renderingRetryGuard{}).WithCandidate(publishedCandidate(t, sts))

	// No serving StatefulSet exists. The image mismatch must precede the health check.
	_, err := m.Reconcile(ctx, testLogger(), cluster)
	require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
	require.ErrorContains(t, err, "does not match spec.version")
	reason, ok := operatorerrors.Reason(err)
	require.True(t, ok)
	require.Equal(t, upgrade.ReasonImageVersionMismatch, reason)
	require.Len(t, locks, 2)
	require.NotNil(t, locks[0])
	require.Equal(t, openbaov1alpha1.ClusterOperationUpgrade, locks[0].Operation)
	require.Equal(t, upgradecore.UpgradeOperationLockHolder, locks[0].Holder)
	require.Nil(t, locks[1])
	require.Nil(t, cluster.Status.OperationLock)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.RollingPreparation())
}
