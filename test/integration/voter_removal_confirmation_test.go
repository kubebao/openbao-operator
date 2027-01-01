//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

type removalInterruption string

const (
	noInterruption  removalInterruption = ""
	requestLost     removalInterruption = "request not delivered"
	responseLost    removalInterruption = "response lost"
	countWriteStops removalInterruption = "count write interrupted"
)

// peerRemoval follows the Raft adapter: only a removal acknowledged in the
// current call returns true. A peer that is already absent returns false.
type peerRemoval struct {
	raft      *rolloutScaleDownRaft
	interrupt removalInterruption
	stopped   bool
	removals  int
	observed  func() // runs when the peer is already absent
}

func (r *peerRemoval) RemoveVoterForScaleDown(
	ctx context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, _ int32, check func(context.Context) error,
) (bool, error) {
	if r.raft.voters < int(from) {
		if r.observed != nil {
			r.observed()
		}
		return false, nil
	}
	if err := check(ctx); err != nil {
		return false, err
	}
	if r.interrupt == requestLost {
		return false, context.DeadlineExceeded
	}
	r.removals++
	r.raft.voters--
	r.stopped = r.interrupt == countWriteStops
	if r.interrupt == responseLost {
		return false, context.DeadlineExceeded
	}
	return true, nil
}

// reader fails each read after a removal, as if the operator stopped there.
func (r *peerRemoval) reader(c client.WithWatch) client.WithWatch {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if r.stopped {
				return apierrors.NewTimeoutError("operator stopped after peer removal", 0)
			}
			return next.Get(ctx, key, obj, opts...)
		},
	})
}

func (f *voterScaleDownFixture) editCluster(t *testing.T, edit func(*api.OpenBaoClusterSpec)) {
	t.Helper()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
	edit(&f.cluster.Spec)
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
}

// interruptRemoval runs one pass that requests the reduction and stops early.
func (f *voterScaleDownFixture) interruptRemoval(t *testing.T, target int32, interrupt removalInterruption) *peerRemoval {
	t.Helper()
	f.reportSettledPool(t, f.original)
	f.editCluster(t, func(s *api.OpenBaoClusterSpec) { s.Replicas = target })
	removal := &peerRemoval{raft: f.raft, interrupt: interrupt}
	f.deps.ScaleDown.Runtime = removal
	f.deps.Kubernetes.APIReader = removal.reader(f.operator)
	if interrupt == countWriteStops {
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
		_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster)
		require.True(t, removal.stopped)
		require.Error(t, err)
	} else {
		f.reconcile(t)
	}
	removal.interrupt, removal.stopped = noInterruption, false
	return removal
}

func (f *voterScaleDownFixture) reportDepartingPodReady(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, *sts.Spec.Replicas-1)}
	require.NoError(t, k8sClient.Get(ctx, key, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	sts.Status.ReadyReplicas = *sts.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

func (f *voterScaleDownFixture) requireVoters(t *testing.T, count int32) *appsv1.StatefulSet {
	t.Helper()
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.original), sts))
	require.Equal(t, count, *sts.Spec.Replicas)
	require.Equal(t, f.original.Spec.Template, sts.Spec.Template)
	return sts
}

// With one voter left, an absent peer cannot show that the old majority
// committed the removal. Both Pods being Ready does not change that.
func TestTwoToOneRequiresConfirmedRemoval(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	logLevel := func(t *testing.T, f *voterScaleDownFixture) {
		f.editCluster(t, func(s *api.OpenBaoClusterSpec) {
			s.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
		})
	}
	for _, tc := range []struct {
		name      string
		interrupt removalInterruption
		change    func(*testing.T, *voterScaleDownFixture)
	}{
		{name: "response lost", interrupt: responseLost},
		{name: "count write interrupted", interrupt: countWriteStops},
		{name: "departing Pod not ready", interrupt: responseLost, change: func(t *testing.T, f *voterScaleDownFixture) {
			markDepartingPodUnavailable(t, f.operator, f.original, false)
		}},
		{name: "configuration changes", interrupt: responseLost, change: logLevel},
		{name: "backup starts", interrupt: countWriteStops, change: func(t *testing.T, f *voterScaleDownFixture) {
			f.seedBackupLock(t)
		}},
		{name: "maintenance enabled", interrupt: countWriteStops, change: func(t *testing.T, f *voterScaleDownFixture) {
			f.editCluster(t, func(s *api.OpenBaoClusterSpec) { s.Maintenance = &api.MaintenanceConfig{Enabled: true} })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 2)
			removal := f.interruptRemoval(t, 1, tc.interrupt)
			f.requireVoters(t, 2)
			require.Equal(t, 1, f.raft.voters)
			if tc.change != nil {
				tc.change(t, f)
			}
			for range 2 {
				f.reconcile(t)
				f.requireVoters(t, 2)
			}
			require.Equal(t, 1, removal.removals)

			// If the peer is a member again, a fresh removal finishes the step.
			f.raft.voters = 2
			f.reportDepartingPodReady(t, f.requireVoters(t, 2))
			f.reconcile(t)
			f.requireVoters(t, 1)
			require.Equal(t, 2, removal.removals)
		})
	}
}

func (f *voterScaleDownFixture) requireMaintenance(t *testing.T, granted bool) {
	t.Helper()
	sts := f.requireVoters(t, 2)
	objects := []client.Object{sts}
	for i := range *sts.Spec.Replicas {
		pod := &corev1.Pod{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, i)}, pod))
		objects = append(objects, pod)
	}
	for _, obj := range objects {
		require.Equal(t, granted, obj.GetAnnotations()[constants.AnnotationMaintenance] == "true", "%T %s", obj, obj.GetName())
	}
}

// Manual recovery can need direct access while the operator waits.
func TestMaintenanceDuringUnconfirmedRemoval(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	set := func(enabled bool) func(*api.OpenBaoClusterSpec) {
		return func(s *api.OpenBaoClusterSpec) { s.Maintenance = &api.MaintenanceConfig{Enabled: enabled} }
	}
	t.Run("grant and revoke", func(t *testing.T) {
		f := newVoterScaleDownFixture(t, 2)
		removal := f.interruptRemoval(t, 1, responseLost)
		f.requireMaintenance(t, false)
		for _, enabled := range []bool{true, false} {
			f.editCluster(t, set(enabled))
			f.reconcile(t)
			f.requireMaintenance(t, enabled)
		}
		require.Equal(t, 1, removal.removals)
	})
	t.Run("grant withdrawn during the pass", func(t *testing.T) {
		f := newVoterScaleDownFixture(t, 2)
		removal := f.interruptRemoval(t, 1, responseLost)
		f.editCluster(t, set(true))
		removal.observed = func() {
			live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
			live.Spec.Maintenance = nil
			require.NoError(t, k8sClient.Update(ctx, live))
		}
		f.reconcile(t)
		f.requireMaintenance(t, false)
		require.Equal(t, 1, removal.removals)
	})
}

func TestInterruptedRemovalThatCanFinish(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name      string
		from      int32
		interrupt removalInterruption
		first     int32
	}{
		{name: "two to one without interruption", from: 2, first: 1},
		{name: "two to one before delivery", from: 2, interrupt: requestLost, first: 2},
		// Two retained voters are a majority of the original three.
		{name: "three to two with absent peer", from: 3, interrupt: responseLost, first: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, tc.from)
			removal := f.interruptRemoval(t, tc.from-1, tc.interrupt)
			f.requireVoters(t, tc.first)
			if tc.first == tc.from {
				f.reconcile(t)
			}
			f.requireVoters(t, tc.from-1)
			require.Equal(t, 1, removal.removals)
		})
	}
}
