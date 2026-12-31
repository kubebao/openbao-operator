package rolling

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const testNamespace = "ns1"

func TestPerformPodByPodUpgrade_ResumesWhenTargetAlreadyRolledOut(t *testing.T) {
	m, cluster, sts, observer := rollingRaftFixture(t, 1)
	completed, err := m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
	if completed || !errors.Is(err, errPartitionRetry) {
		t.Fatalf("first observation: completed=%v err=%v", completed, err)
	}
	for _, name := range []string{"bao-1", "bao-2"} {
		peer := observer.state.Servers[name]
		peer.LastContact = "500us"
		observer.state.Servers[name] = peer
	}
	completed, err = m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
	if err != nil || !completed {
		t.Fatalf("fresh caught-up observation: completed=%v err=%v", completed, err)
	}
	if cluster.Status.Upgrade.CurrentPartition != 1 || len(cluster.Status.Upgrade.CompletedPods) != 2 {
		t.Fatalf("unexpected progress: %+v", cluster.Status.Upgrade)
	}
	if err := m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts); err != nil {
		t.Fatal(err)
	}
	if *sts.Spec.UpdateStrategy.RollingUpdate.Partition != 0 {
		t.Fatalf("partition=%d", *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	}
	jobs := &batchv1.JobList{}
	if err := m.client.List(t.Context(), jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("unexpected step-down Jobs: %d", len(jobs.Items))
	}
}

// Only stale, released images need deletion. Readiness on a different
// revision, or a lagging cached observation, cannot confirm a replacement.
func TestActivationObservesOnePod(t *testing.T) {
	for _, tc := range []struct {
		name, revision                       string
		partition                            int32
		wrongImage, ready, deleted, complete bool
	}{
		{name: "old revision", revision: oldRaftRevision, ready: true},
		{name: "new revision", revision: updatedRaftRevision, ready: true, complete: true},
		{name: "starting", revision: updatedRaftRevision},
		{name: "failed old image", revision: oldRaftRevision, wrongImage: true, deleted: true},
		{name: "wrong image on new revision", revision: updatedRaftRevision, wrongImage: true, ready: true, deleted: true},
		{name: "normal replacement", revision: oldRaftRevision, wrongImage: true, ready: true},
		{name: "locked voter", revision: oldRaftRevision, wrongImage: true, partition: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, _ := rollingRaftFixture(t, 1)
			cluster.Spec.Replicas = 1
			sts.Spec.Replicas = ptr.To(int32(1))
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = &tc.partition
			require.NoError(t, m.client.Update(ctx, sts))
			pod := &corev1.Pod{}
			key := client.ObjectKey{Namespace: sts.Namespace, Name: "bao-0"}
			require.NoError(t, m.client.Get(ctx, key, pod))
			pod.Labels[appsv1.StatefulSetRevisionLabel] = tc.revision
			if tc.wrongImage {
				pod.Spec.Containers[0].Image = priorVoterImage
			}
			require.NoError(t, m.client.Update(ctx, pod))
			if !tc.ready {
				pod.Status.Conditions = nil
				require.NoError(t, m.client.Status().Update(ctx, pod))
			}
			complete, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.complete, complete)
			err = m.client.Get(ctx, key, pod)
			if tc.deleted {
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Zero(t, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

func TestRollingWaitStages_TimeoutsMarkUpgradeFailed(t *testing.T) {
	tests := []struct {
		name       string
		startedAgo time.Duration
		wait       func(*Manager, context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, string) (bool, error)
		wantReason string
		wantMsg    string
	}{
		{
			name:       "revision update timeout",
			startedAgo: upgrade.DefaultPodReadyTimeout + time.Minute,
			wait: func(m *Manager, ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
				cluster.Status.Upgrade.CurrentPartition = 1
				return m.performPodByPodUpgrade(ctx, logger, cluster)
			},
			wantReason: upgrade.ReasonPodNotReady,
			wantMsg:    fmt.Sprintf(upgrade.MessagePodNotReady, "c1-0", upgrade.DefaultPodReadyTimeout),
		},
		{
			name:       "pod ready timeout",
			startedAgo: upgrade.DefaultPodReadyTimeout + time.Minute,
			wait: func(m *Manager, ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
				return false, markResumeUpgradeTimeout(cluster, podName)
			},
			wantReason: upgrade.ReasonPodNotReady,
			wantMsg:    fmt.Sprintf(upgrade.MessagePodNotReady, "c1-0", upgrade.DefaultPodReadyTimeout),
		},
		{
			name:       "pod health timeout",
			startedAgo: upgrade.DefaultPodReadyTimeout + upgrade.DefaultHealthCheckTimeout + time.Minute,
			wait: func(m *Manager, ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
				return m.waitForPodHealthy(ctx, logger, cluster, podName)
			},
			wantReason: upgrade.ReasonHealthCheckFailed,
			wantMsg:    fmt.Sprintf(upgrade.MessageHealthCheckFailed, "c1-0", "timeout"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = appsv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = openbaov1alpha1.AddToScheme(scheme)

			startedAt := metav1.NewTime(time.Now().Add(-tt.startedAgo))
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNamespace},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Upgrade: &openbaov1alpha1.UpgradeProgress{
						StartedAt: &startedAt,
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
				return &openbaoapi.MockClusterActions{}, nil
			}, nil)

			ok, err := tt.wait(mgr, context.Background(), testr.New(t), cluster, "c1-0")
			if err == nil {
				t.Fatal("expected timeout error")
			}
			if ok {
				t.Fatal("expected wait stage to remain incomplete")
			}
			if cluster.Status.Upgrade == nil {
				t.Fatal("expected upgrade status to remain present")
			}
			if cluster.Status.Upgrade.Failure == nil || cluster.Status.Upgrade.Failure.Reason != tt.wantReason {
				t.Fatalf("Failure=%#v, want reason %q", cluster.Status.Upgrade.Failure, tt.wantReason)
			}
			if cluster.Status.Upgrade.Failure.Message != tt.wantMsg {
				t.Fatalf("Failure.Message=%q, want %q", cluster.Status.Upgrade.Failure.Message, tt.wantMsg)
			}
		})
	}
}
