package restore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type restartClient struct {
	membership portopenbao.RaftConfigurationResponse
	stepDowns  int
	afterRead  func()
	err        error
}

func (c *restartClient) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	if c.afterRead != nil {
		c.afterRead()
	}
	return &c.membership, c.err
}

func (c *restartClient) StepDownLeader(context.Context) error {
	c.stepDowns++
	c.membership.Config.Servers[0].Leader = false
	c.membership.Config.Servers[1].Leader = true
	return c.err
}

func restartFixture(t *testing.T) (*restoreRecoveryFixture, *restartClient, []corev1.Pod) {
	t.Helper()
	f := newRestoreRecoveryFixture(t)
	require.NoError(t, f.step(t))
	f.finishAcceptedRestore(t)
	cluster := f.cluster(t)
	cluster.Spec.TLS.Mode = api.TLSModeACME
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, f.base.Update(t.Context(), cluster))
	request := f.restore(t)
	request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Resume"}
	require.NoError(t, f.base.Update(t.Context(), request))
	bao := &restartClient{}
	var pods []corev1.Pod
	for _, name := range []string{cluster.Name, cluster.Name + "-read"} {
		replicas := cluster.Spec.Replicas
		if name != cluster.Name {
			replicas = 1
		}
		sts := &appsv1.StatefulSet{}
		err := f.base.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, sts)
		if apierrors.IsNotFound(err) {
			sts = managedVoterStatefulSetForCluster(&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			}, cluster)
			require.NoError(t, f.base.Create(t.Context(), sts))
		} else {
			require.NoError(t, err)
		}
		sts.UID = types.UID(name + "-sts")
		sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
		require.NoError(t, f.base.Update(t.Context(), sts))
		for i := int32(0); i < replicas; i++ {
			name := fmt.Sprintf("%s-%d", name, i)
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: name, UID: types.UID(name + "-original"),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID, Controller: ptr.To(true)}},
			}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			require.NoError(t, f.base.Create(t.Context(), &pod))
			pods = append(pods, pod)
			bao.membership.Config.Servers = append(bao.membership.Config.Servers, portopenbao.RaftServer{
				NodeID: name, Voter: sts.Name == cluster.Name, Leader: name == cluster.Name+"-0",
			})
		}
	}
	return f, bao, pods
}

func restartManager(f *restoreRecoveryFixture, bao *restartClient) *Manager {
	m := NewManager(f.client, f.scheme, nil, nil, "").WithReader(f.base)
	m.recoveryClientFor = func(context.Context, *api.OpenBaoCluster, string) (RecoveryClient, error) { return bao, nil }
	m.readHealth = func(_ context.Context, config portopenbao.ClientConfig) (*portopenbao.HealthStatus, error) {
		leader := ""
		for _, peer := range bao.membership.Config.Servers {
			if peer.Leader {
				leader = peer.NodeID
			}
		}
		return &portopenbao.HealthStatus{Initialized: true, Standby: !strings.Contains(config.BaseURL, "://"+leader+".")}, nil
	}
	return m
}

func TestResumeUsesActiveVoterForOperatorAccess(t *testing.T) {
	for _, election := range []bool{false, true} {
		t.Run(fmt.Sprintf("electionDuringCheck=%t", election), func(t *testing.T) {
			f, bao, pods := restartFixture(t)
			peers := bao.membership.Config.Servers
			peers[0].Leader = false
			peers[1].Leader = true
			m := restartManager(f, bao)
			var connected []string
			m.recoveryClientFor = func(_ context.Context, _ *api.OpenBaoCluster, pod string) (RecoveryClient, error) {
				connected = append(connected, pod)
				for i := range peers {
					if peers[i].NodeID == pod && peers[i].Leader {
						if election && len(connected) == 1 {
							peers[1].Leader = false
							peers[2].Leader = true
						}
						return bao, nil
					}
				}
				return nil, errors.New("restored operator role is unavailable on the standby")
			}

			result, err := m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.Equal(t, []string{pods[1].Name}, connected)
			require.NoError(t, err)
			if election {
				require.Equal(t, restoreRequeueJobCheck, result.RequeueAfter)
				request := f.restore(t)
				require.Nil(t, request.Status.Restart)
				condition := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
				require.NotNil(t, condition)
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, ReasonRecoveryHealthUnavailable, condition.Reason)
				require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				f.requireLockHeld(t)
				_, err = m.Reconcile(t.Context(), logr.Discard(), request)
				require.NoError(t, err)
				require.Equal(t, []string{pods[1].Name, pods[2].Name}, connected)
			}
			require.NotNil(t, f.restore(t).Status.Restart)
			require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			f.requireLockHeld(t)
		})
	}
}

func TestResumeRestartsOnceAcrossLostResponses(t *testing.T) {
	for _, lostAt := range []string{"intent", "delete", "completion", "release", "disposition"} {
		t.Run(lostAt, func(t *testing.T) {
			f, bao, originals := restartFixture(t)
			lost := false
			deletes := map[string]int{}
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					pod, ok := obj.(*corev1.Pod)
					require.True(t, ok)
					require.NotNil(t, f.restore(t).Status.Restart, "intent must precede deletion")
					require.Equal(t, "true", pod.Annotations[constants.AnnotationMaintenance])
					require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
					f.requireLockHeld(t)
					deletes[pod.Name]++
					require.Equal(t, 1, deletes[pod.Name], "replacement must never be restarted again")
					if err := c.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					if lostAt == "delete" && !lost {
						lost = true
						return errors.New("response lost")
					}
					return nil
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*api.OpenBaoCluster); ok && lostAt == "release" && !lost {
						lost = true
						return errors.New("response lost")
					}
					return nil
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if r, ok := obj.(*api.OpenBaoRestore); ok && !lost && r.Status.Restart != nil &&
						((lostAt == "intent" && r.Status.Restart.CompletedAt == nil) ||
							(lostAt == "completion" && r.Status.Restart.CompletedAt != nil) ||
							(lostAt == "disposition" && r.Status.AdministratorDisposition != "")) {
						lost = true
						return errors.New("response lost")
					}
					return nil
				},
			})
			for range 20 {
				request := f.restore(t)
				_, err := restartManager(f, bao).Reconcile(t.Context(), logr.Discard(), request)
				if err != nil {
					require.ErrorContains(t, err, "response lost")
				}
				// Model StatefulSet replacement, leaving each new Pod unready for one poll.
				for i := range originals {
					pod := &corev1.Pod{}
					err := f.base.Get(t.Context(), client.ObjectKeyFromObject(&originals[i]), pod)
					if apierrors.IsNotFound(err) {
						pod = originals[i].DeepCopy()
						pod.ResourceVersion = ""
						pod.UID += "-replacement"
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
						require.NoError(t, f.base.Create(t.Context(), pod))
					} else {
						require.NoError(t, err)
						pod.Status.Conditions[0].Status = corev1.ConditionTrue
						require.NoError(t, f.base.Status().Update(t.Context(), pod))
					}
				}
				if f.restore(t).Status.AdministratorDisposition != "" {
					break
				}
			}
			request := f.restore(t)
			require.True(t, lost)
			require.Len(t, deletes, len(originals))
			require.Equal(t, 1, bao.stepDowns)
			require.Equal(t, api.RestoreAdministratorResume, request.Status.AdministratorDisposition)
			require.Equal(t, api.RestorePhaseUnknown, request.Status.Phase)
			require.NotNil(t, request.Status.Restart.CompletedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.cluster(t).Status.OperationLock)
			require.Equal(t, 1, f.jobCreates)
		})
	}
}

func replaceRestartPod(t *testing.T, f *restoreRecoveryFixture, pod *corev1.Pod) {
	t.Helper()
	require.NoError(t, f.base.Delete(t.Context(), pod))
	pod.ResourceVersion = ""
	pod.UID += "-replacement"
	require.NoError(t, f.base.Create(t.Context(), pod))
}

type restartPodWrites struct {
	marked, deleted []types.UID
}

func observeRestartPodWrites(t *testing.T, f *restoreRecoveryFixture, standby types.UID, afterMaintenance func()) *restartPodWrites {
	t.Helper()
	writes := &restartPodWrites{}
	var version string
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			pod, ok := obj.(*corev1.Pod)
			require.True(t, ok, "unexpected release or other patch on %T", obj)
			require.Equal(t, "true", pod.Annotations[constants.AnnotationMaintenance])
			writes.marked = append(writes.marked, pod.UID)
			require.NoError(t, c.Patch(ctx, obj, patch, opts...))
			version = pod.ResourceVersion
			if afterMaintenance != nil {
				afterMaintenance()
				afterMaintenance = nil
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			writes.deleted = append(writes.deleted, obj.GetUID())
			pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			require.NotNil(t, pre)
			require.Equal(t, &standby, pre.UID)
			require.NotEmpty(t, version)
			require.Equal(t, &version, pre.ResourceVersion)
			return c.Delete(ctx, obj, opts...)
		},
	})
	return writes
}

func TestResumeConfirmsPeersBeforeDisruption(t *testing.T) {
	const (
		duringLogin      = "login"
		afterMaintenance = "maintenance"
		replacement      = "replacement"
		metadata         = "label"
	)
	for _, tc := range []struct {
		name   string
		leader bool
		change string
	}{
		{name: "standby loses a ready peer"},
		{name: "standby peer replaced", change: replacement},
		{name: "peer label changed", change: metadata},
		{name: "peer lost after maintenance", change: afterMaintenance},
		{name: "leader loses reader", leader: true},
		{name: "reader replaced before step-down", leader: true, change: replacement},
		{name: "reader lost during leader login", leader: true, change: duringLogin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, bao, pods := restartFixture(t)
			ctx := t.Context()
			_, err := restartManager(f, bao).Reconcile(ctx, logr.Discard(), f.restore(t))
			require.NoError(t, err)
			intent := f.restore(t).Status.Restart
			require.NotNil(t, intent)
			require.Nil(t, intent.CompletedAt)
			// Keep the candidate unchanged so a stale disruption could actually commit.
			require.Len(t, pods, 4)
			peer := &pods[2]
			replaceRestartPod(t, f, peer)
			if tc.leader {
				replaceRestartPod(t, f, &pods[1])
				peer = &pods[3]
				replaceRestartPod(t, f, peer)
			}
			injected := false
			change := func() {
				require.False(t, injected)
				injected = true
				switch tc.change {
				case replacement:
					replaceRestartPod(t, f, peer)
				case metadata:
					peer.Labels = map[string]string{"example.com/note": "observed"}
					require.NoError(t, f.base.Update(ctx, peer))
				default:
					peer.Status.Conditions[0].Status = corev1.ConditionFalse
					require.NoError(t, f.base.Status().Update(ctx, peer))
				}
			}
			var afterPatch func()
			if tc.change == afterMaintenance {
				afterPatch = change
			}
			writes := observeRestartPodWrites(t, f, pods[1].UID, afterPatch)
			m := restartManager(f, bao)
			switch tc.change {
			case duringLogin:
				calls := 0
				m.recoveryClientFor = func(context.Context, *api.OpenBaoCluster, string) (RecoveryClient, error) {
					calls++
					if calls == 2 {
						change()
					}
					return bao, nil
				}
			case afterMaintenance: // The writer injects this change after the patch commits.
			default:
				bao.afterRead = func() { bao.afterRead = nil; change() }
			}
			_, err = m.Reconcile(ctx, logr.Discard(), f.restore(t))
			require.NoError(t, err)
			require.True(t, injected)
			if tc.change != metadata {
				if tc.change == afterMaintenance {
					require.Equal(t, []types.UID{pods[1].UID}, writes.marked)
				} else {
					require.Empty(t, writes.marked)
				}
				require.Empty(t, writes.deleted)
				require.Zero(t, bao.stepDowns)
				current := f.restore(t).Status
				require.Equal(t, intent, current.Restart)
				require.Empty(t, current.AdministratorDisposition)
				condition := meta.FindStatusCondition(current.Conditions, constants.RestoreRecoveryReleasedConditionType)
				require.NotNil(t, condition)
				require.Equal(t, ReasonRecoveryWaitingForPod, condition.Reason)
				require.Contains(t, condition.Message, peer.Name)
				f.requireLockHeld(t)
				require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				if tc.change != replacement {
					peer.Status.Conditions[0].Status = corev1.ConditionTrue
					require.NoError(t, f.base.Status().Update(ctx, peer))
				}
				writes.marked = nil
				_, err = restartManager(f, bao).Reconcile(ctx, logr.Discard(), f.restore(t))
				require.NoError(t, err)
			}
			if tc.leader {
				require.Equal(t, 1, bao.stepDowns)
				require.Empty(t, writes.marked)
				require.Empty(t, writes.deleted)
			} else {
				require.Zero(t, bao.stepDowns)
				require.Equal(t, []types.UID{pods[1].UID}, writes.marked)
				require.Equal(t, []types.UID{pods[1].UID}, writes.deleted)
			}
			f.requireLockHeld(t)
			require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Equal(t, 1, f.jobCreates)
		})
	}
}

func TestResumeRechecksCompletedRestartBeforeRelease(t *testing.T) {
	const (
		beforeCompletion = "reader replaced before completion"
		lostRelease      = "hold release response lost"
		replacedTarget   = "target replaced"
		readerLost       = "reader unready during membership read"
		readerReplaced   = "reader replaced during membership read"
		readerMetadata   = "reader metadata changed during membership read"
	)
	for _, change := range []string{
		"ready", "reader unready", "lock lost", "membership changed", replacedTarget, lostRelease, readerLost, readerReplaced, readerMetadata, beforeCompletion,
	} {
		t.Run(change, func(t *testing.T) {
			f, bao, pods := restartFixture(t)
			request, cluster := f.restore(t), f.cluster(t)
			request.Status.Execution.TargetUID = cluster.UID
			require.NotEmpty(t, cluster.UID)
			require.NoError(t, f.base.Status().Update(t.Context(), request))
			reconcile := func() *api.OpenBaoRestore {
				t.Helper()
				_, err := restartManager(f, bao).Reconcile(t.Context(), logr.Discard(), f.restore(t))
				require.NoError(t, err)
				require.Equal(t, 1, f.jobCreates)
				require.Zero(t, bao.stepDowns)
				for i := range pods {
					current := &corev1.Pod{}
					require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(&pods[i]), current))
					require.Equal(t, pods[i].UID, current.UID)
					require.Equal(t, pods[i].Status.Conditions, current.Status.Conditions)
					require.Empty(t, current.Annotations[constants.AnnotationMaintenance])
				}
				return f.restore(t)
			}
			require.NotNil(t, reconcile().Status.Restart)
			// Model ready StatefulSet replacements for every original voter and reader.
			for i := range pods {
				replaceRestartPod(t, f, &pods[i])
			}
			if change == beforeCompletion {
				bao.afterRead = func() {
					bao.afterRead = nil
					replaceRestartPod(t, f, &pods[len(pods)-1])
				}
				blocked := reconcile().Status
				require.Nil(t, bao.afterRead)
				require.Nil(t, blocked.Restart.CompletedAt)
				require.Empty(t, blocked.AdministratorDisposition)
				f.requireLockHeld(t)
				require.Equal(t, string(request.UID), f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			}
			completed := reconcile().Status
			cluster = f.cluster(t)
			require.Equal(t, cluster.UID, completed.Execution.TargetUID)
			require.NotNil(t, completed.Restart.CompletedAt)
			require.Empty(t, completed.AdministratorDisposition)
			require.Equal(t, string(request.UID), cluster.Annotations[constants.AnnotationRestoreHold])
			f.requireLockHeld(t)

			// A persisted hold alone cannot rule out a rejected or retried release.
			// Count attempts before forwarding, including on the successful control.
			var releases int
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					target, ok := obj.(*api.OpenBaoCluster)
					require.True(t, ok, "unexpected write to %T after completion", obj)
					require.Equal(t, completed.Execution.TargetUID, target.UID)
					require.NotContains(t, target.Annotations, constants.AnnotationRestoreHold)
					releases++
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
					t.Fatalf("unexpected delete of %T %q after completion", obj, obj.GetName())
					return nil
				},
			})
			reconcileBlocked := func(reason string) string {
				t.Helper()
				blocked := reconcile().Status
				require.Zero(t, releases, "attempted release without authority")
				held := f.cluster(t)
				require.Equal(t, string(request.UID), held.Annotations[constants.AnnotationRestoreHold],
					"unexpected release with disposition %q", blocked.AdministratorDisposition)
				require.Equal(t, cluster.Status.OperationLock, held.Status.OperationLock)
				require.Empty(t, blocked.AdministratorDisposition)
				condition := meta.FindStatusCondition(blocked.Conditions, constants.RestoreRecoveryReleasedConditionType)
				require.NotNil(t, condition)
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, reason, condition.Reason)
				return condition.Message
			}
			switch change {
			case "reader unready", lostRelease:
				if change == lostRelease {
					// Model a committed hold removal before the lock was released.
					delete(cluster.Annotations, constants.AnnotationRestoreHold)
					require.NoError(t, f.base.Update(t.Context(), cluster))
				}
				reader := &pods[len(pods)-1]
				require.Equal(t, cluster.Name+"-read-0", reader.Name)
				reader.Status.Conditions[0].Status = corev1.ConditionFalse
				require.NoError(t, f.base.Status().Update(t.Context(), reader))
				if change == "reader unready" {
					require.Contains(t, reconcileBlocked(ReasonRecoveryWaitingForPod), reader.Name)
					reader.Status.Conditions[0].Status = corev1.ConditionTrue
					require.NoError(t, f.base.Status().Update(t.Context(), reader))
				}
			case readerLost, readerReplaced, readerMetadata:
				reader := &pods[len(pods)-1]
				require.Equal(t, cluster.Name+"-read-0", reader.Name)
				bao.afterRead = func() {
					bao.afterRead = nil
					switch change {
					case readerLost:
						reader.Status.Conditions[0].Status = corev1.ConditionFalse
						require.NoError(t, f.base.Status().Update(t.Context(), reader))
					case readerReplaced:
						replaceRestartPod(t, f, reader)
					case readerMetadata:
						reader.Labels = map[string]string{"example.com/note": "observed"}
						require.NoError(t, f.base.Update(t.Context(), reader))
					}
				}
				if change != readerMetadata {
					require.Contains(t, reconcileBlocked(ReasonRecoveryWaitingForPod), reader.Name)
					require.Nil(t, bao.afterRead)
					if change == readerLost {
						reader.Status.Conditions[0].Status = corev1.ConditionTrue
						require.NoError(t, f.base.Status().Update(t.Context(), reader))
					}
				}
			case "membership changed":
				servers := bao.membership.Config.Servers
				bao.membership.Config.Servers = servers[:1]
				reconcileBlocked(ReasonRecoveryMembershipChanged)
				bao.membership.Config.Servers = servers
			case "lock lost":
				lock := cluster.Status.OperationLock
				cluster.Status.OperationLock = nil
				require.NoError(t, f.base.Status().Update(t.Context(), cluster))
				require.Nil(t, f.cluster(t).Status.OperationLock)
				reconcileBlocked(ReasonRecoveryBlocked)
				cluster.Status.OperationLock = lock
				require.NoError(t, f.base.Status().Update(t.Context(), cluster))
			case replacedTarget:
				cluster.UID = "recreated-cluster"
				require.NoError(t, f.base.Update(t.Context(), cluster))
				require.NotEqual(t, completed.Execution.TargetUID, f.cluster(t).UID)
				require.Contains(t, reconcileBlocked(ReasonRecoveryBlocked), "UID")
				return
			}

			resumed := reconcile()
			require.Nil(t, bao.afterRead, "expected membership observation")
			if change == lostRelease {
				require.Zero(t, releases)
			} else {
				require.Equal(t, 1, releases)
			}
			require.Equal(t, api.RestoreAdministratorResume, resumed.Status.AdministratorDisposition)
			require.Equal(t, completed.Restart, resumed.Status.Restart)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.cluster(t).Status.OperationLock)
			delete(resumed.Annotations, constants.AnnotationRestoreAcknowledge)
			require.NoError(t, f.base.Update(t.Context(), resumed))
			require.NoError(t, f.step(t))
			require.Equal(t, api.RestorePhaseUnknown, f.restore(t).Status.Phase, "existing target application is unconfirmed")
			require.Equal(t, 1, f.jobCreates)
		})
	}
}

func TestResumeCanAbandonDuringRestart(t *testing.T) {
	for _, released := range []bool{false, true} {
		t.Run(fmt.Sprintf("holdReleased=%t", released), func(t *testing.T) {
			f, bao, _ := restartFixture(t)
			m := restartManager(f, bao)
			_, err := m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.NoError(t, err)
			request := f.restore(t)
			require.NotNil(t, request.Status.Restart)
			if released {
				// Model a crash after releasing the target but before disposition is stored.
				request.Status.Restart.CompletedAt = ptr.To(metav1.Now())
				require.NoError(t, f.base.Status().Update(t.Context(), request))
				cluster := f.cluster(t)
				delete(cluster.Annotations, constants.AnnotationRestoreHold)
				require.NoError(t, f.base.Update(t.Context(), cluster))
			}
			request.Annotations[constants.AnnotationRestoreAcknowledge] = string(request.UID) + "/Abandon"
			require.NoError(t, f.base.Update(t.Context(), request))
			_, err = m.Reconcile(t.Context(), logr.Discard(), request)
			require.NoError(t, err)
			require.Equal(t, api.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
			require.True(t, f.cluster(t).Spec.Paused)
		})
	}
}

func TestResumePreservesHoldWhenRecoveryChanges(t *testing.T) {
	for _, change := range []string{"trust", "membership", "statefulset", "target identity", "lock"} {
		t.Run(change, func(t *testing.T) {
			f, bao, originals := restartFixture(t)
			m := restartManager(f, bao)
			_, err := m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.NoError(t, err)
			switch change {
			case "trust":
				bao.err = errors.New("operator JWT rejected")
			case "membership":
				bao.membership.Config.Servers = bao.membership.Config.Servers[:1]
			case "statefulset":
				sts := &appsv1.StatefulSet{}
				require.NoError(t, f.base.Get(t.Context(), client.ObjectKey{Namespace: originals[0].Namespace, Name: originals[0].OwnerReferences[0].Name}, sts))
				sts.UID = "new-statefulset"
				require.NoError(t, f.base.Update(t.Context(), sts))
			default:
				cluster := f.cluster(t)
				if change == "target identity" {
					cluster.UID = "new-target"
				} else {
					cluster.Status.OperationLock.Holder = "other"
				}
				if change == "target identity" {
					require.NoError(t, f.base.Update(t.Context(), cluster))
				} else {
					require.NoError(t, f.base.Status().Update(t.Context(), cluster))
				}
			}
			result, err := m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.Empty(t, f.restore(t).Status.AdministratorDisposition)
			require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			if change == "statefulset" || change == "lock" {
				// Operator-defined blockers stay visible and keep the regular poll.
				require.NoError(t, err)
				require.Equal(t, restoreRequeueJobCheck, result.RequeueAfter)
				condition := meta.FindStatusCondition(f.restore(t).Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
				require.NotNil(t, condition)
				require.Equal(t, ReasonRecoveryBlocked, condition.Reason)
				require.NotContains(t, condition.Message, "inspect the controller error")
			}
			for _, original := range originals {
				pod := &corev1.Pod{}
				require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(&original), pod))
				require.Equal(t, original.UID, pod.UID)
			}
		})
	}
}

func TestResumeReportsBlockedPodAndSanitizesProviderErrors(t *testing.T) {
	for _, state := range []string{"unready pod", "operator access"} {
		t.Run(state, func(t *testing.T) {
			f, bao, pods := restartFixture(t)
			m := restartManager(f, bao)
			if state == "unready pod" {
				pod := pods[1].DeepCopy()
				pod.Status.Conditions = nil
				require.NoError(t, f.base.Status().Update(t.Context(), pod))
			} else {
				bao.err = errors.New("provider-response-secret-token")
			}
			_, _ = m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			request := f.restore(t)
			condition := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.NotContains(t, request.Status.Message, "provider-response-secret-token")
			if state == "unready pod" {
				require.Equal(t, ReasonRecoveryWaitingForPod, condition.Reason)
				require.Contains(t, request.Status.Message, pods[1].Name)
			} else {
				require.Equal(t, ReasonRecoveryAccessUnavailable, condition.Reason)
			}
			f.requireLockHeld(t)
		})
	}
}

func TestRetainedResumeWaitsForManagedTemplate(t *testing.T) {
	f, bao, originals := restartFixture(t)
	cluster := f.cluster(t)
	cluster.Spec.Replicas = 1
	cluster.Spec.ReadReplicas = nil
	request := f.restore(t)
	cluster.Annotations[constants.AnnotationRestoreOrigin] = string(request.UID)
	require.NoError(t, f.base.Update(t.Context(), cluster))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(cluster), sts))
	sts.Spec.Replicas = ptr.To(int32(1))
	require.NoError(t, f.base.Update(t.Context(), sts))
	bao.membership.Config.Servers = bao.membership.Config.Servers[:1]
	request.Status.Target = &api.RestoreTargetStatus{UID: cluster.UID}
	require.NoError(t, f.base.Status().Update(t.Context(), request))
	m := restartManager(f, bao)
	calls := 0
	preparationError := errors.New("template patch failed")
	m.WithRetainedTargetPreparer(func(_ context.Context, target *api.OpenBaoCluster, uid types.UID) (string, error) {
		calls++
		require.Equal(t, sts.UID, uid)
		require.Equal(t, string(request.UID), target.Annotations[constants.AnnotationRestoreHold])
		require.NotNil(t, f.restore(t).Status.Restart, "durable authenticated intent must precede template preparation")
		return "managed-config", preparationError
	})
	done, err := m.restartAcknowledgedTarget(t.Context(), request, cluster)
	require.NoError(t, err)
	require.False(t, done)
	require.Zero(t, calls)
	request = f.restore(t)
	done, err = m.restartAcknowledgedTarget(t.Context(), request, cluster)
	require.ErrorIs(t, err, preparationError)
	require.False(t, done)
	require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(&originals[0]), &corev1.Pod{}))
	preparationError = nil
	// Model a replacement that started during a partial handoff and cannot become
	// Ready on the old template. It still needs the managed-template restart.
	pod := originals[0].DeepCopy()
	require.NoError(t, f.base.Delete(t.Context(), pod))
	pod.ResourceVersion = ""
	pod.UID = "old-template-replacement"
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, f.base.Create(t.Context(), pod))
	done, err = m.restartAcknowledgedTarget(t.Context(), request, cluster)
	require.ErrorContains(t, err, "Restarting Pod")
	require.False(t, done)
	require.True(t, apierrors.IsNotFound(f.base.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})))
	pod.ResourceVersion = ""
	pod.UID = "managed-replacement"
	pod.Annotations = map[string]string{constants.AnnotationConfigHash: "managed-config"}
	require.NoError(t, f.base.Create(t.Context(), pod))
	done, err = m.restartAcknowledgedTarget(t.Context(), request, cluster)
	require.ErrorContains(t, err, "become Ready")
	require.False(t, done)
	require.Nil(t, f.restore(t).Status.Restart.CompletedAt)
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, f.base.Status().Update(t.Context(), pod))
	done, err = m.restartAcknowledgedTarget(t.Context(), request, cluster)
	require.NoError(t, err)
	require.False(t, done)
	require.NotNil(t, f.restore(t).Status.Restart.CompletedAt)
	done, err = m.restartAcknowledgedTarget(t.Context(), f.restore(t), cluster)
	require.NoError(t, err)
	require.True(t, done)
}

func (f *restoreRecoveryFixture) requireHandoff(t *testing.T) {
	t.Helper()
	cluster := f.cluster(t)
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle}
	require.NoError(t, f.base.Status().Update(t.Context(), cluster))
}

func TestRestoreCommitNeedsVerifiedHandoff(t *testing.T) {
	for _, duringPreparation := range []bool{false, true} {
		t.Run(fmt.Sprintf("duringPreparation=%t", duringPreparation), func(t *testing.T) {
			f := newRestoreRecoveryFixture(t)
			if duringPreparation {
				var switched bool
				f.client = interceptor.NewClient(f.base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*appsv1.StatefulSet); ok && !switched {
						f.requireHandoff(t)
						switched = true
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			} else {
				f.requireHandoff(t)
			}
			require.ErrorContains(t, f.step(t), "RollingUpdate")
			require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			f.requireLockHeld(t)
			require.Zero(t, f.jobCreates)
		})
	}
}

func TestRestoreCanObserveAndAbandonBeforeHandoff(t *testing.T) {
	f := newRestoreRecoveryFixture(t)
	require.NoError(t, f.step(t))
	f.requireHandoff(t)
	f.finishAcceptedRestore(t)
	request := f.restore(t)
	request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Abandon"}
	require.NoError(t, f.base.Update(t.Context(), request))
	require.NoError(t, f.step(t))
	require.Equal(t, api.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
	require.True(t, f.cluster(t).Spec.Paused)
	require.Nil(t, f.cluster(t).Status.OperationLock)
	require.Equal(t, 1, f.jobCreates)
}

func TestResumeRechecksHandoffBeforeRestart(t *testing.T) {
	for _, duringElection := range []bool{false, true} {
		t.Run(fmt.Sprintf("duringElection=%t", duringElection), func(t *testing.T) {
			f, bao, pods := restartFixture(t)
			m := restartManager(f, bao)
			_, err := m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.NoError(t, err)
			require.NotNil(t, f.restore(t).Status.Restart)
			if duringElection {
				m.recoveryClientFor = func(context.Context, *api.OpenBaoCluster, string) (RecoveryClient, error) {
					f.requireHandoff(t)
					return bao, nil
				}
			} else {
				f.requireHandoff(t)
			}
			_, err = m.Reconcile(t.Context(), logr.Discard(), f.restore(t))
			require.NoError(t, err)
			condition := meta.FindStatusCondition(f.restore(t).Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
			require.NotNil(t, condition)
			require.Equal(t, ReasonRecoveryBlocked, condition.Reason)
			require.Contains(t, condition.Message, "RollingUpdate")
			f.requireLockHeld(t)
			require.NotEmpty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Zero(t, bao.stepDowns)
			for i := range pods {
				current := &corev1.Pod{}
				require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(&pods[i]), current))
				require.Empty(t, current.Annotations[constants.AnnotationMaintenance])
			}
		})
	}
}

func TestAbandonWithNameOnlyRestoreLock(t *testing.T) {
	f := newRestoreRecoveryFixture(t)
	require.NoError(t, f.step(t))
	f.finishAcceptedRestore(t)
	request := f.restore(t)
	request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Abandon"}
	require.NoError(t, f.base.Update(t.Context(), request))
	cluster := f.cluster(t)
	// Release 0.7.1 records the request name without a UID.
	lock := cluster.Status.OperationLock
	lock.RequestUID = ""
	lock.Message = "restore " + request.Namespace + "/" + request.Name
	require.NoError(t, f.base.Status().Update(t.Context(), cluster))
	hold := cluster.Annotations[constants.AnnotationRestoreHold]
	require.NotEmpty(t, hold)
	require.NoError(t, f.step(t))
	blocked := f.restore(t)
	require.Empty(t, blocked.Status.AdministratorDisposition)
	condition := meta.FindStatusCondition(blocked.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, ReasonRecoveryBlocked, condition.Reason)
	require.Contains(t, condition.Message, "previous operator")
	unchanged := f.cluster(t)
	require.Equal(t, hold, unchanged.Annotations[constants.AnnotationRestoreHold])
	require.Equal(t, lock, unchanged.Status.OperationLock)
	require.False(t, unchanged.Spec.Paused)

	// A compatible controller completes lock cleanup. Reconcile again
	// with the same acknowledgement and the original target.
	unchanged.Status.OperationLock = nil
	require.NoError(t, f.base.Status().Update(t.Context(), unchanged))
	require.NoError(t, f.step(t))
	require.Equal(t, api.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
	require.True(t, f.cluster(t).Spec.Paused)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Equal(t, 1, f.jobCreates)
}

func TestPreparedRestoreExpiresBeforeHandoff(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "own lock", true: "different request"}[replaced], func(t *testing.T) {
			f := newRestoreRecoveryFixture(t)
			f.requireHandoff(t)
			prepared := f.restore(t)
			expired := metav1.NewTime(time.Now().Add(-constants.DefaultRestorePreparationTimeout - time.Minute))
			prepared.Status.Execution.PreparedAt = &expired
			require.NoError(t, f.base.Status().Update(t.Context(), prepared))
			c := f.cluster(t)
			if replaced {
				c.Status.OperationLock.RequestUID = "another"
				require.NoError(t, f.base.Status().Update(t.Context(), c))
			}
			require.NoError(t, f.step(t))
			stored := f.restore(t)
			require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
			require.Contains(t, stored.Status.Message, "preparation deadline")
			require.Nil(t, stored.Status.Execution.CommittedAt)
			require.Zero(t, f.jobCreates)
			if !replaced {
				require.Nil(t, f.cluster(t).Status.OperationLock)
			} else {
				require.Equal(t, c.Status.OperationLock, f.cluster(t).Status.OperationLock)
			}
		})
	}
}
