package rolling

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// leaderStub answers for the selected Pod. Raft decides whether it leads.
type leaderStub struct {
	configuration          *portopenbao.RaftConfigurationResponse
	prepareErr, requestErr error
	afterLogin, onRequest  func()
	logins, requests       int
}

func (s *leaderStub) PrepareVoterStepDown(_ context.Context, _ *api.OpenBaoCluster, pod string) (portopenbao.LeaderStepDown, error) {
	s.logins++
	if s.afterLogin != nil {
		s.afterLogin()
	}
	if s.prepareErr != nil || (s.configuration != nil && !portopenbao.IsVoterLeader(s.configuration, pod)) {
		return nil, s.prepareErr
	}
	return s, nil
}

func (s *leaderStub) StepDownLeader(context.Context) error {
	s.requests++
	if s.onRequest != nil {
		s.onRequest()
	}
	return s.requestErr
}

// stepDownFixture has to replace bao-2, which leads the pool.
type stepDownFixture struct {
	*testing.T
	m        *Manager
	cluster  *api.OpenBaoCluster
	sts      *appsv1.StatefulSet
	observer *rollingMembershipStub
	leaders  *leaderStub
	samples  int
}

const stepDownTarget = "bao-2"

func newStepDownFixture(t *testing.T) *stepDownFixture {
	t.Helper()
	m, cluster, sts, observer := rollingRaftFixture(t, 3)
	f := &stepDownFixture{T: t, m: m, cluster: cluster, sts: sts, observer: observer,
		leaders: &leaderStub{configuration: observer.configuration}}
	m.WithLeaderRuntime(f.leaders)
	priorRollingVoter(t, m, stepDownTarget)
	f.elect(stepDownTarget)
	return f
}

func (f *stepDownFixture) elect(leader string) {
	f.Helper()
	labelRollingLeader(f.T, f.m, leader)
	f.observer.state.Leader = leader
	for i := range f.observer.configuration.Config.Servers {
		server := &f.observer.configuration.Config.Servers[i]
		server.Leader = server.NodeID == leader
	}
	for id, peer := range f.observer.state.Servers {
		peer.LastTerm++
		f.observer.state.Servers[id] = peer
	}
	f.sample()
}

// A shorter contact time proves a newer sample.
func (f *stepDownFixture) sample() {
	f.samples++
	for id, peer := range f.observer.state.Servers {
		peer.LastContact = fmt.Sprintf("%dus", 900-f.samples)
		f.observer.state.Servers[id] = peer
	}
}

// Each pass starts from the stored status, as after a controller restart.
func (f *stepDownFixture) pass() error {
	f.Helper()
	f.sample()
	require.NoError(f, f.m.reader.Get(f.Context(), client.ObjectKeyFromObject(f.cluster), f.cluster))
	f.m.WithVoterRolloutGuard(workloadsvc.NewManager(f.m.client, f.m.scheme, "").WithRaftMembershipReader(f.observer))
	_, err := f.m.reconcileUpgradeExecution(f.Context(), logr.Discard(), f.cluster)
	require.NoError(f, f.m.reader.Get(f.Context(), client.ObjectKeyFromObject(f.cluster), f.cluster))
	require.NoError(f, f.m.reader.Get(f.Context(), client.ObjectKeyFromObject(f.sts), f.sts))
	return err
}

func (f *stepDownFixture) requireHeld(requests int) {
	f.Helper()
	require.Equal(f, requests, f.leaders.requests)
	require.EqualValues(f, 3, portworkload.VoterPartition(f.sts), "the voter must not be released")
	require.Empty(f, f.cluster.Status.Upgrade.CompletedPods)
}

// The voter can step down even when its reply is lost. A restarted controller
// asks again only while that voter still leads.
func TestStepDownRepeatsAfterLostReply(t *testing.T) {
	f := newStepDownFixture(t)
	require.NoError(t, f.pass())
	f.requireHeld(0) // The first Raft observation cannot authorize a step-down.
	require.Nil(t, f.cluster.Status.Upgrade.LastStepDownTime)

	f.leaders.requestErr = errors.New("connection reset by peer")
	require.NoError(t, f.pass())
	f.requireHeld(1)
	requested := f.cluster.Status.Upgrade.LastStepDownTime.DeepCopy()
	require.NotNil(t, requested)
	require.NoError(t, f.pass())
	f.requireHeld(2)
	require.Equal(t, requested, f.cluster.Status.Upgrade.LastStepDownTime, "a repeated request must not extend the deadline")

	f.elect("bao-0")
	require.NoError(t, f.pass())
	f.requireHeld(2) // The new leader needs its own Raft observations.
	require.NoError(t, f.pass())
	require.Equal(t, 2, f.leaders.requests)
	require.EqualValues(t, 2, portworkload.VoterPartition(f.sts))

	replaced := retryOrderPod(t, f.m, stepDownTarget)
	replaced.Labels[appsv1.StatefulSetRevisionLabel] = updatedRaftRevision
	replaced.Spec.Containers[0].Image = f.cluster.Spec.Image
	require.NoError(t, f.m.client.Update(t.Context(), replaced))
	require.NoError(t, f.pass())
	require.NoError(t, f.pass())
	require.Equal(t, []int32{2}, f.cluster.Status.Upgrade.CompletedPods)
	require.Nil(t, f.cluster.Status.Upgrade.LastStepDownTime, "the next voter needs its own deadline")
	require.Nil(t, f.cluster.Status.Upgrade.Failure)
}

// The target can lose an election after the last check. It redirects the
// request, and the new leader keeps its leadership.
func TestStepDownElectionBeforeRequest(t *testing.T) {
	f := newStepDownFixture(t)
	require.NoError(t, f.pass())
	f.leaders.onRequest = func() { f.elect("bao-0") }
	f.leaders.requestErr = portopenbao.NewAPIError("step-down", http.StatusTemporaryRedirect, nil)
	require.NoError(t, f.pass())
	f.requireHeld(1)
	require.NoError(t, f.pass())
	require.NoError(t, f.pass())
	require.Equal(t, 1, f.leaders.requests)
	require.True(t, portopenbao.IsVoterLeader(f.observer.configuration, "bao-0"))
	require.EqualValues(t, 2, portworkload.VoterPartition(f.sts))
	require.Nil(t, f.cluster.Status.Upgrade.Failure)
}

func TestStepDownRequiresCurrentTargetAndSafePool(t *testing.T) {
	for name, change := range map[string]func(*stepDownFixture){
		"remaining voter lags": func(f *stepDownFixture) {
			peer := f.observer.state.Servers["bao-1"]
			peer.Healthy, peer.LastIndex = false, 10
			f.observer.state.Servers["bao-1"] = peer
		},
		"attempt changed during the Raft reads": func(f *stepDownFixture) {
			f.observer.afterRead = func() {
				live := &api.OpenBaoCluster{}
				require.NoError(f, f.m.reader.Get(f.Context(), client.ObjectKeyFromObject(f.cluster), live))
				live.Status.Upgrade.ExecutionID = supersedingExecutionID
				require.NoError(f, f.m.client.Status().Update(f.Context(), live))
			}
		},
		"StatefulSet changed during the Raft reads": func(f *stepDownFixture) {
			f.observer.afterRead = func() {
				live := &appsv1.StatefulSet{}
				require.NoError(f, f.m.reader.Get(f.Context(), client.ObjectKeyFromObject(f.sts), live))
				live.Labels = map[string]string{"example.com/edited": "now"}
				require.NoError(f, f.m.client.Update(f.Context(), live))
			}
		},
		"voter changed during the Raft reads": func(f *stepDownFixture) {
			f.observer.afterRead = func() {
				pod := retryOrderPod(f.T, f.m, stepDownTarget)
				pod.Labels["example.com/edited"] = "now"
				require.NoError(f, f.m.client.Update(f.Context(), pod))
			}
		},
		"voter recreated after the login": func(f *stepDownFixture) {
			f.leaders.afterLogin = func() {
				pod := retryOrderPod(f.T, f.m, stepDownTarget)
				require.NoError(f, f.m.client.Delete(f.Context(), pod))
				pod.ResourceVersion, pod.UID = "", "new-uid"
				require.NoError(f, f.m.client.Create(f.Context(), pod))
			}
		},
		"login fails": func(f *stepDownFixture) { f.leaders.prepareErr = errors.New("connection refused") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepDownFixture(t)
			require.NoError(t, f.pass())
			change(f)
			require.NoError(t, f.pass())
			f.requireHeld(0)
			require.Equal(t, 2, f.leaders.logins)
			require.Nil(t, f.cluster.Status.Upgrade.LastStepDownTime)
			require.Nil(t, f.cluster.Status.Upgrade.Failure)
		})
	}
}

func TestStepDownSkipsFollower(t *testing.T) {
	for name, leaderLabel := range map[string]string{"label names the leader": "bao-0", "label is stale": stepDownTarget} {
		t.Run(name, func(t *testing.T) {
			f := newStepDownFixture(t)
			f.elect("bao-0")
			labelRollingLeader(t, f.m, leaderLabel)
			require.NoError(t, f.pass())
			require.NoError(t, f.pass())
			require.Zero(t, f.leaders.requests)
			require.Equal(t, leaderLabel == stepDownTarget, f.leaders.logins > 0)
			require.EqualValues(t, 2, portworkload.VoterPartition(f.sts))
		})
	}

	f := newStepDownFixture(t)
	f.sts.Spec.Replicas = ptr.To(int32(1))
	done, err := f.m.transferLeadership(t.Context(), logr.Discard(), f.cluster, f.sts, retryOrderPod(t, f.m, stepDownTarget))
	require.NoError(t, err)
	require.True(t, done, "a single voter has no successor")
	require.Zero(t, f.leaders.logins)
}

func TestFailedStepDownHoldsVoter(t *testing.T) {
	refuse := func(f *stepDownFixture) {
		f.leaders.requestErr = portopenbao.NewAPIError("step-down", http.StatusForbidden, nil)
	}
	expire := func(f *stepDownFixture) {
		f.cluster.Status.Upgrade.LastStepDownTime = ptr.To(metav1.NewTime(time.Now().Add(-upgrade.DefaultStepDownTimeout - time.Second)))
		require.NoError(f, f.m.client.Status().Update(f.Context(), f.cluster))
	}
	for _, tc := range []struct {
		name, reason, message string
		requests              int
		change                func(*stepDownFixture)
	}{
		{"refused", upgrade.ReasonStepDownFailed, "OpenBao refused to step down leader bao-2", 1, refuse},
		{"deadline passed", upgrade.ReasonStepDownTimeout, "Leader step-down timed out for pod bao-2", 0, expire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStepDownFixture(t)
			require.NoError(t, f.pass())
			tc.change(f)
			require.Error(t, f.pass())
			f.requireHeld(tc.requests)
			require.NotNil(t, f.cluster.Status.Upgrade.Failure)
			require.Equal(t, tc.reason, f.cluster.Status.Upgrade.Failure.Reason)
			require.Contains(t, f.cluster.Status.Upgrade.Failure.Message, tc.message)
			require.Equal(t, upgradeWaitForRetry, decideUpgrade(f.cluster).action)
		})
	}

	// A late transfer still counts. Only a voter that keeps leading times out.
	f := newStepDownFixture(t)
	expire(f)
	f.elect("bao-0")
	require.NoError(t, f.pass())
	require.NoError(t, f.pass())
	require.EqualValues(t, 2, portworkload.VoterPartition(f.sts))
	require.Nil(t, f.cluster.Status.Upgrade.Failure)
}

func heldUpgradeLock() *api.OperationLockStatus {
	return &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
}

const supersedingExecutionID = "newer"

func TestRollingLateReleasePreservesNewAttempt(t *testing.T) {
	cluster := retryExecutionCluster()
	cluster.Spec.Upgrade.Requests = nil
	cluster.Status.Initialized = true
	cluster.Status.OperationLock = heldUpgradeLock()
	base := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).WithObjects(cluster).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	changed := false
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			const statusSubresource = "status"
			if !changed && sub == statusSubresource {
				changed = true
				fresh := &api.OpenBaoCluster{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), fresh))
				fresh.Status.Upgrade.ExecutionID = supersedingExecutionID
				fresh.Status.Upgrade.Failure = nil
				require.NoError(t, c.Status().Update(ctx, fresh))
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	m := &Manager{client: c, reader: base}
	_, err := m.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, supersedingExecutionID, cluster.Status.Upgrade.ExecutionID)
	require.True(t, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
}

func TestRollingCompletionKeepsChangedAttempt(t *testing.T) {
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"paused":          func(c *api.OpenBaoCluster) { c.Spec.Paused = true },
		"new attempt":     func(c *api.OpenBaoCluster) { c.Status.Upgrade.ExecutionID = supersedingExecutionID },
		"changed version": func(c *api.OpenBaoCluster) { c.Status.CurrentVersion = c.Status.Upgrade.FromVersion },
	} {
		t.Run(name, func(t *testing.T) {
			cluster := completedCluster()
			live := cluster.DeepCopy()
			change(live)
			c := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
				WithObjects(withoutUpgradeStatus(live)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, c, live)
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			require.ErrorIs(t, m.clearRetiredUpgrade(t.Context(), cluster), operatorerrors.ErrTransientKubernetesAPI)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			require.NotNil(t, live.Status.Upgrade)
		})
	}
}

func TestRollingCompletionWaitsForRestore(t *testing.T) {
	c := completedCluster()
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore"}
	live := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).WithObjects(withoutUpgradeStatus(c)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	seedUpgradeStatus(t, live, c)
	m := &Manager{client: live, reader: live, adminOpsMutator: testAdminOpsMutator(live)}
	before := c.Status.DeepCopy()
	result, err := m.Reconcile(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(c), c))
	require.Equal(t, before.Upgrade, c.Status.Upgrade)
	require.Equal(t, before.OperationLock, c.Status.OperationLock)
}

func completedCluster() *api.OpenBaoCluster {
	cluster := retryExecutionCluster()
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	progress := cluster.Status.Upgrade
	progress.CompletedAt, progress.Failure = ptr.To(metav1.Now()), nil
	progress.CurrentPartition, progress.CompletedPods = 0, []int32{2, 1, 0}
	return cluster
}
