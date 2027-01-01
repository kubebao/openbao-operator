package openbaocluster

import (
	"fmt"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/workload"
)

// A rejected edit changes the requested generation, count and version. The
// installed voters still need peer discovery and an accurate health report.
func TestRejectedEditSimulation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newServingWorld(t, 3)
		ctx := t.Context()
		w.seedRaft(3)
		life, _ := w.bind()
		w.install(life)
		set := w.set()
		c := w.cluster()
		installed := c.Status.CurrentVersion
		c.Generation++
		c.Spec.Version, c.Spec.Image, c.Spec.Replicas = "2.7.1", "openbao/openbao:2.7.1", 5
		require.NoError(t, w.store.Update(ctx, c))
		before := w.servingPool()
		key := client.ObjectKey{Namespace: set.Namespace, Name: set.Spec.ServiceName}
		for step := 1; step <= 2; step++ {
			// Lose discovery on either side of the first rejection. Rebuild
			// both reconcilers so that the second pass has no cached decision.
			peer := &corev1.Service{}
			require.NoError(t, w.store.Get(ctx, key, peer))
			require.NoError(t, w.store.Delete(ctx, peer))
			life, health := w.bind()
			_, err := life.Reconcile(ctx, w.req)
			require.NoError(t, err)
			current := w.cluster()
			require.NotNil(t, current.Status.Workload)
			require.NotNil(t, current.Status.Workload.LastError)
			require.Equal(t, constants.ReasonDowngradeBlocked, current.Status.Workload.LastError.Reason)
			require.Equal(t, installed, current.Status.CurrentVersion)
			require.Nil(t, current.Status.OperationLock)
			require.Equal(t, set.Spec.Template, w.set().Spec.Template)
			restored := &corev1.Service{}
			require.NoError(t, w.store.Get(ctx, key, restored))
			require.True(t, metav1.IsControlledBy(restored, c))
			require.Equal(t, corev1.ClusterIPNone, restored.Spec.ClusterIP)
			require.NotEmpty(t, restored.Spec.Selector)
			pods := &corev1.PodList{}
			require.NoError(t, w.store.List(ctx, pods, client.InNamespace(set.Namespace), client.MatchingLabels(restored.Spec.Selector)))
			require.Len(t, pods.Items, len(before.Pods))
			for i := range pods.Items {
				require.True(t, metav1.IsControlledBy(&pods.Items[i], set))
			}
			require.Equal(t, before, w.servingPool())
			report := w.checkServingReport(health, step, "rejected downgrade")
			require.Equal(t, ptr.To(int32(3)), report.Ready)
			require.Nil(t, report.Updated)
			report.Updated = report.Ready
			require.Equal(t, history.Fail, lifecycle.Verdict(lifecycle.CheckVoterStatus(step, &before, report)))
		}
	})
}

// Health can reconcile while Lifecycle has yet to publish an edit. Keep
// Lifecycle idle after installation and change one input between reports.
func TestServingPopulationSimulation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newServingWorld(t, 5)
		ctx := t.Context()
		life, health := w.bind()
		w.install(life)
		step := 0
		observe := func(name string) lifecycle.VoterReport {
			t.Helper()
			step++
			return w.checkServingReport(health, step, name)
		}
		initial := observe("five voters serving")
		require.Equal(t, ptr.To(int32(5)), initial.Updated)

		c := w.cluster()
		c.Generation++
		c.Spec.Replicas = 3
		c.Spec.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{editKey: editedRevision}}
		require.NoError(t, w.store.Update(ctx, c))
		queued := observe("smaller population and same-version edit queued")
		require.Equal(t, ptr.To(int32(5)), queued.Ready)
		require.Nil(t, queued.Updated)
		// A replacement created while the user edit is queued still adopts
		// the existing template. Neither its new UID nor its version proves
		// that the new request has been published.
		old := w.servingPod(4)
		require.NoError(t, w.store.Delete(ctx, old))
		unknown := observe("serving ordinal absent")
		require.Nil(t, unknown.Ready)
		replacement := old.DeepCopy()
		replacement.UID = "replaced-pod"
		replacement.ResourceVersion = ""
		replacement.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, w.store.Create(ctx, replacement))
		other := w.servingPod(3)
		other.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, w.store.Status().Update(ctx, other))
		require.Nil(t, observe("StatefulSet count lags behind Pods").Ready)

		set := w.set()
		set.Status.ReadyReplicas, set.Status.AvailableReplicas = 3, 3
		require.NoError(t, w.store.Status().Update(ctx, set))
		partial := observe("three Ready out of five serving")
		require.Equal(t, ptr.To(int32(3)), partial.Ready)
		require.Equal(t, "False", partial.Available)
		for ordinal := range int32(3) {
			p := w.servingPod(ordinal)
			p.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, w.store.Status().Update(ctx, p))
		}
		set = w.set()
		set.Status.ReadyReplicas, set.Status.AvailableReplicas = 0, 0
		require.NoError(t, w.store.Status().Update(ctx, set))
		zero := observe("verified zero Ready voters")
		require.Equal(t, ptr.To(int32(0)), zero.Ready)
		require.Equal(t, "False", zero.Available)
		require.Nil(t, zero.Updated)

		// Reverting only the replica request leaves a same-version edit.
		// The old template is still serving, even with five Ready voters.
		c = w.cluster()
		c.Generation++
		c.Spec.Replicas = 5
		require.NoError(t, w.store.Update(ctx, c))
		for ordinal := range int32(5) {
			p := w.servingPod(ordinal)
			p.Status.Conditions[0].Status = corev1.ConditionTrue
			require.NoError(t, w.store.Status().Update(ctx, p))
		}
		set = w.set()
		set.Status.ReadyReplicas, set.Status.AvailableReplicas = 5, 5
		require.NoError(t, w.store.Status().Update(ctx, set))
		recovered := observe("count reverted while edit stays queued")
		require.Equal(t, "True", recovered.Available)
		require.Nil(t, recovered.Updated)
	})
}

func (w *voterWorld) checkServingReport(health *healthReconciler, step int, name string) lifecycle.VoterReport {
	t := w.t
	t.Helper()
	before := w.servingPool()
	_, err := health.Reconcile(t.Context(), w.req)
	require.NoError(t, err, name)
	require.Equal(t, before, w.servingPool(), "Health changed the serving observation")
	report := w.voterReport(name)
	findings := lifecycle.CheckVoterStatus(step, &before, report)
	require.Equal(t, history.Pass, lifecycle.Verdict(findings), "%s: %+v", name, findings)
	return report
}

func (w *voterWorld) voterReport(name string) lifecycle.VoterReport {
	w.t.Helper()
	t, c := w.t, w.cluster()
	condition := func(kind string) string {
		t.Helper()
		got := meta.FindStatusCondition(c.Status.Conditions, kind)
		require.NotNil(t, got, "%s: missing %s", name, kind)
		require.Equal(t, c.Generation, got.ObservedGeneration, "%s: stale %s", name, kind)
		return string(got.Status)
	}
	report := lifecycle.VoterReport{
		Available:       condition(string(api.ConditionAvailable)),
		TemplateCurrent: condition(string(api.ConditionVoterTemplateCurrent)),
	}
	if voters := c.Status.Voters; voters != nil {
		report.Ready, report.Updated = voters.ReadyReplicas, voters.UpdatedReplicas
	}
	return report
}

func (w *voterWorld) servingPod(ordinal int32) *corev1.Pod {
	w.t.Helper()
	key := w.req.NamespacedName
	key.Name = fmt.Sprintf("%s-%d", key.Name, ordinal)
	p := &corev1.Pod{}
	require.NoError(w.t, w.store.Get(w.t.Context(), key, p))
	return p
}

// The scenario changes the API only between dispatches. A watch with
// unobserved writes cannot supply this same stable input.
func (w *voterWorld) servingPool() workload.ServingPool {
	w.t.Helper()
	set, c := w.set(), w.cluster()
	generation, err := strconv.ParseInt(set.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	require.NoError(w.t, err)
	owner := metav1.GetControllerOf(set)
	require.NotNil(w.t, owner, "missing owner of serving StatefulSet")
	require.NotNil(w.t, set.Spec.Replicas)
	view := workload.ServingPool{
		ClusterUID: string(c.UID), SetOwnerUID: string(owner.UID), SetUID: string(set.UID),
		Generation: c.Generation, Publication: generation, Desired: c.Spec.Replicas, Replicas: *set.Spec.Replicas,
		SetName: set.Name, SetGeneration: set.Generation, SetObserved: set.Status.ObservedGeneration,
		SetReplicas: set.Status.Replicas, SetReady: set.Status.ReadyReplicas, Revision: set.Status.UpdateRevision,
		PublishedEdit: set.Spec.Template.Annotations[editKey],
	}
	if c.Spec.PodMetadata != nil {
		view.RequestedEdit = c.Spec.PodMetadata.Annotations[editKey]
	}
	list := &corev1.PodList{}
	require.NoError(w.t, w.store.List(w.t.Context(), list, client.InNamespace(set.Namespace)))
	for i := range list.Items {
		p := &list.Items[i]
		parent := metav1.GetControllerOf(p)
		require.NotNil(w.t, parent, "missing owner of %s", p.Name)
		require.Nil(w.t, p.DeletionTimestamp)
		require.Equal(w.t, corev1.PodRunning, p.Status.Phase)
		var ready *bool
		for _, cond := range p.Status.Conditions {
			if cond.Type == corev1.PodReady && (cond.Status == corev1.ConditionTrue || cond.Status == corev1.ConditionFalse) {
				ready = ptr.To(cond.Status == corev1.ConditionTrue)
			}
		}
		view.Pods = append(view.Pods, workload.ServingPod{
			Name: p.Name, UID: string(p.UID), SetUID: string(parent.UID),
			Edit:     p.Annotations[editKey],
			Revision: p.Labels[appsv1.StatefulSetRevisionLabel], Ready: ready,
		})
	}
	return view
}
