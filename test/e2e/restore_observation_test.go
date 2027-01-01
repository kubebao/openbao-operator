//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/restore"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

// observedRestore follows a restore onto an existing target. It watches every
// update of the target from preparation until release, so a hold that is lost
// for a moment fails the case, also while the controller is being replaced.
type observedRestore struct {
	c           client.WithWatch
	source      *api.OpenBaoCluster
	request     *api.OpenBaoRestore
	target      *objectHistory[*api.OpenBaoCluster]
	reservation restoreReservation
	restarts    managedRestarts
}

func submitObservedRestore(ctx context.Context, c client.WithWatch, source *api.OpenBaoCluster, request *api.OpenBaoRestore) *observedRestore {
	GinkgoHelper()
	live := &api.OpenBaoCluster{}
	Expect(c.Get(ctx, client.ObjectKeyFromObject(source), live)).To(Succeed())
	Expect(live.UID).To(Equal(source.UID))
	Expect(idleBackupSource(live)).To(Succeed())
	r := &observedRestore{c: c, source: live, request: request}
	r.restarts.original = podUIDs(r.listPods(ctx).Items)
	Expect(c.Create(ctx, request)).To(Succeed())

	Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(request), request)).To(Succeed())
		Expect(request.Status.Phase).NotTo(Equal(api.RestorePhaseFailed))
		g.Expect(request.Status.Execution).NotTo(BeNil())
		g.Expect(meta.IsStatusConditionTrue(request.Status.Conditions, restore.RestoreConfigurationConditionType)).To(BeTrue())
	}, framework.DefaultLongWaitTimeout, time.Second).Should(Succeed())

	Expect(c.Get(ctx, client.ObjectKeyFromObject(source), live)).To(Succeed())
	var err error
	r.target, err = watchObject(ctx, c, live, &api.OpenBaoClusterList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.target.stopWatching)
	r.reservation = restoreReservation{request: request.UID, generation: r.source.Generation}
	Expect(r.reservation.observe(live)).To(Succeed())
	return r
}

// checkRunning fails once the executor is done. Replacing the controller then
// would say nothing about a restore that is still in progress.
func (r *observedRestore) checkRunning(ctx context.Context) error {
	current := &api.OpenBaoRestore{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(r.request), current); err != nil {
		return err
	}
	if current.Status.Phase != api.RestorePhaseRunning {
		return fmt.Errorf("restore %s is %s, want Running", current.Name, current.Status.Phase)
	}
	return r.readTarget(ctx)
}

// listPods returns the voters and readers of the target.
func (r *observedRestore) listPods(ctx context.Context) *core.PodList {
	GinkgoHelper()
	pods := &core.PodList{}
	Expect(r.c.List(ctx, pods, client.InNamespace(r.source.Namespace), client.MatchingLabels{constants.LabelOpenBaoCluster: r.source.Name},
		client.HasLabels{constants.LabelOpenBaoWorkloadPool})).To(Succeed())
	want := r.source.Spec.Replicas
	if readers := r.source.Spec.ReadReplicas; readers != nil {
		want += readers.Replicas
	}
	Expect(pods.Items).To(HaveLen(int(want)))
	return pods
}

func podUIDs(pods []core.Pod) map[string]types.UID {
	uids := make(map[string]types.UID, len(pods))
	for i := range pods {
		uids[pods[i].Name] = pods[i].UID
	}
	return uids
}

func (r *observedRestore) awaitHold(ctx context.Context) {
	GinkgoHelper()
	waitForHeldRestore(ctx, r.c, r.request)
	Expect(r.checkHeld(ctx)).To(Succeed())
	claim := r.request.Status.SubmissionClaim
	Expect(claim.Digest).To(Equal(r.request.Spec.Source.ExpectedDigest))
	Expect(r.restarts.original).To(HaveKeyWithValue(claim.TargetPodName, claim.TargetPodUID))
	Expect(podUIDs(r.listPods(ctx).Items)).To(Equal(r.restarts.original), "a Pod restarted before the administrator's decision")
}

// checkHeld compares the request with its first held state and drains the
// target's history through a fresh read.
func (r *observedRestore) checkHeld(ctx context.Context) error {
	current := &api.OpenBaoRestore{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(r.request), current); err != nil {
		return err
	}
	want, got := r.request.Status, current.Status
	if current.UID != r.request.UID || got.Phase != api.RestorePhaseUnknown || got.AdministratorDisposition != "" || got.Restart != nil ||
		!equality.Semantic.DeepEqual(got.Execution, want.Execution) || !equality.Semantic.DeepEqual(got.SubmissionClaim, want.SubmissionClaim) {
		return fmt.Errorf("held restore %s changed before the administrator's decision", r.request.Name)
	}
	if err := r.readTarget(ctx); err != nil {
		return err
	}
	if !r.reservation.held {
		return fmt.Errorf("no restore hold on %s", r.source.Name)
	}
	return nil
}

func (r *observedRestore) readTarget(ctx context.Context) error {
	return r.target.readThrough(ctx, r.c, &api.OpenBaoCluster{}, r.reservation.observe)
}

// This exercises healthy local nodes. It does not qualify process fencing on
// an unreachable node.
func (r *observedRestore) resume(ctx context.Context) {
	GinkgoHelper()
	pods := r.listPods(ctx)
	// Start from the readiness at the same LIST version. A peer can be
	// unavailable even if no later event mentions it.
	for i := range pods.Items {
		Expect(r.restarts.observe(&pods.Items[i], false)).To(Succeed())
	}
	stream, err := r.c.Watch(ctx, &core.PodList{}, client.InNamespace(r.source.Namespace),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: pods.ResourceVersion}})
	Expect(err).NotTo(HaveOccurred())
	defer stream.Stop()
	Expect(r.checkHeld(ctx)).To(Succeed())
	Expect(r.c.Patch(ctx, restoreDecision(r.request, "Resume"), client.MergeFrom(r.request))).To(Succeed())

	wait, cancel := context.WithTimeout(ctx, framework.DefaultLongWaitTimeout)
	defer cancel()
	for !r.restarts.done() {
		event, err := nextWatchEvent(wait, stream)
		Expect(err).NotTo(HaveOccurred(), "waiting for replacement Pods")
		Expect(event.Object).To(BeAssignableToTypeOf(&core.Pod{}))
		Expect(r.restarts.observe(event.Object.(*core.Pod), event.Type == watch.Deleted)).To(Succeed())
	}
	current := &api.OpenBaoRestore{}
	read := func(g Gomega) {
		GinkgoHelper()
		g.Expect(r.c.Get(ctx, client.ObjectKeyFromObject(r.request), current)).To(Succeed())
		Expect(current.UID).To(Equal(r.request.UID))
	}
	Eventually(func(g Gomega) {
		read(g)
		g.Expect(current.Status.Restart).NotTo(BeNil())
		g.Expect(current.Status.Restart.CompletedAt).NotTo(BeNil())
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	recorded := make(map[string]types.UID)
	for _, pod := range current.Status.Restart.Pods {
		recorded[pod.Name] = pod.UID
	}
	Expect(recorded).To(Equal(r.restarts.original))

	r.reservation.restarted = true
	Eventually(func(g Gomega) {
		read(g)
		g.Expect(current.Status.AdministratorDisposition).To(Equal(api.RestoreAdministratorResume))
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	Expect(current.Status.Phase).To(Equal(api.RestorePhaseUnknown))
	Expect(meta.IsStatusConditionTrue(current.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)).To(BeTrue())
	Expect(r.readTarget(ctx)).To(Succeed())
	Expect(r.reservation.released).To(BeTrue(), "the request reported Resume before the operator released the target")
	Expect(podUIDs(r.listPods(ctx).Items)).To(Equal(r.restarts.replaced))
	*r.request = *current
	verifyReleaseAndDelete(ctx, r.c, r.request)
}

// restoreReservation follows the lock and the hold on the restore target. The
// lock comes first. Neither may change until the managed restarts are
// complete. Then the operator removes the hold and after that the lock.
type restoreReservation struct {
	request                 types.UID
	generation              int64
	restarted               bool // Set by the caller after it read the completed restarts.
	acquired                *metav1.Time
	held, cleared, released bool
}

func (r *restoreReservation) observe(c *api.OpenBaoCluster) error {
	lock, hold := c.Status.OperationLock, c.Annotations[constants.AnnotationRestoreHold]
	locked := lock != nil && lock.Operation == api.ClusterOperationRestore && lock.RequestUID == r.request &&
		(r.acquired == nil || r.acquired.Equal(lock.AcquiredAt))
	switch {
	case c.Generation != r.generation:
		return fmt.Errorf("the spec of restore target %s changed", c.Name)
	case locked && hold == string(r.request) && !r.cleared:
		r.held = true
	case locked && hold == "" && !r.held:
	case locked && hold == "" && r.restarted && !r.released:
		r.cleared = true
	case lock == nil && hold == "" && r.cleared:
		r.released = true
	default:
		return fmt.Errorf("restore target %s has hold %q and lock %+v (held=%t restarted=%t cleared=%t released=%t)",
			c.Name, hold, lock, r.held, r.restarted, r.cleared, r.released)
	}
	if lock != nil {
		r.acquired = lock.AcquiredAt
	}
	return nil
}

func TestE2EFixtureRestoreReservation(t *testing.T) {
	target := func(hold string, acquired int64) *api.OpenBaoCluster {
		c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "target", Generation: 4}}
		if hold != "" {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: hold}
		}
		if acquired != 0 {
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, RequestUID: "request", AcquiredAt: ptr.To(metav1.Unix(acquired, 0))}
		}
		return c
	}
	reserved, held, unheld, free := target("", 1), target("request", 1), target("", 1), target("", 0)
	edited, other := target("request", 1), target("request", 1)
	edited.Generation++
	other.Status.OperationLock.RequestUID = "another"
	for name, tc := range map[string]struct {
		before, after []*api.OpenBaoCluster // Around the completed restarts.
		ok            bool
	}{
		"released in order":        {[]*api.OpenBaoCluster{reserved, held, held}, []*api.OpenBaoCluster{held, unheld, free, free}, true},
		"hold lost early":          {[]*api.OpenBaoCluster{reserved, held, unheld}, nil, false},
		"lock lost":                {[]*api.OpenBaoCluster{held, target("request", 0)}, nil, false},
		"lock taken again":         {[]*api.OpenBaoCluster{held, target("request", 2)}, nil, false},
		"another request":          {[]*api.OpenBaoCluster{held, other}, nil, false},
		"another hold":             {[]*api.OpenBaoCluster{held, target("another", 1)}, nil, false},
		"spec changed":             {[]*api.OpenBaoCluster{held, edited}, nil, false},
		"lock released first":      {[]*api.OpenBaoCluster{held}, []*api.OpenBaoCluster{target("request", 0)}, false},
		"both released at once":    {[]*api.OpenBaoCluster{held}, []*api.OpenBaoCluster{free}, false},
		"held again after release": {[]*api.OpenBaoCluster{held}, []*api.OpenBaoCluster{unheld, free, held}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := restoreReservation{request: "request", generation: 4}
			var err error
			for i, c := range append(tc.before, tc.after...) {
				require.NoError(t, err, "only the last update may be wrong")
				r.restarted = i >= len(tc.before)
				err = r.observe(c)
			}
			require.Equal(t, tc.ok, err == nil, "%v", err)
			require.Equal(t, tc.ok, r.released && err == nil)
		})
	}
}

// managedRestarts follows one Pod watch. The operator can choose any order.
// It must mark each original Pod, and wait for its ready replacement before
// it deletes another one.
type managedRestarts struct {
	original, replaced map[string]types.UID
	unready            map[string]bool
	changing           string
}

func (r *managedRestarts) observe(pod *core.Pod, deleted bool) error {
	original, tracked := r.original[pod.Name]
	if !tracked {
		return nil
	}
	if r.unready == nil {
		r.unready, r.replaced = make(map[string]bool), make(map[string]types.UID)
	}
	leaving := deleted || pod.DeletionTimestamp != nil
	switch {
	case pod.UID == original && leaving:
		if r.changing == "" && len(r.unready) != 0 {
			return fmt.Errorf("deletion of %s began with unready Pods %v", pod.Name, r.unready)
		}
		if r.changing != "" && r.changing != pod.Name || r.replaced[pod.Name] != "" || pod.Annotations[constants.AnnotationMaintenance] != "true" {
			return fmt.Errorf("unmarked or concurrent deletion of %s while replacing %q", pod.Name, r.changing)
		}
		r.changing = pod.Name
		return nil
	case pod.UID != original && (leaving || r.changing != pod.Name && r.replaced[pod.Name] != pod.UID):
		return fmt.Errorf("unexpected replacement of %s", pod.Name)
	}
	if !isPodReady(pod) {
		r.unready[pod.Name] = true
		return nil
	}
	delete(r.unready, pod.Name)
	if pod.UID != original {
		r.replaced[pod.Name] = pod.UID
		if r.changing == pod.Name {
			r.changing = ""
		}
	}
	return nil
}

func (r *managedRestarts) done() bool {
	return r.changing == "" && len(r.unready) == 0 && len(r.replaced) == len(r.original)
}

func TestE2EFixtureManagedRestarts(t *testing.T) {
	type event struct {
		name, uid               string
		ready, leaving, deleted bool
		unmarked                bool
	}
	first := []event{{name: "a", uid: "a1", leaving: true}, {name: "a", uid: "a1", deleted: true}, {name: "a", uid: "a2"}, {name: "a", uid: "a2", ready: true}}
	second := []event{{name: "b", uid: "b1", leaving: true}, {name: "b", uid: "b1", deleted: true}, {name: "b", uid: "b2", ready: true}}
	for name, tc := range map[string]struct {
		events []event
		ok     bool
	}{
		"one at a time":           {append(first[:4:4], second...), true},
		"both at once":            {append(first[:2:2], second[0]), false},
		"before the peer is back": {append(first[:3:3], second[0]), false},
		"with an unready peer":    {[]event{{name: "b", uid: "b1"}, first[0]}, false},
		"unmarked":                {[]event{{name: "a", uid: "a1", leaving: true, unmarked: true}}, false},
		"replacement replaced":    {append(first[:4:4], event{name: "a", uid: "a3", ready: true}), false},
		"replacement deleted":     {append(first[:4:4], event{name: "a", uid: "a2", leaving: true}), false},
	} {
		t.Run(name, func(t *testing.T) {
			r := managedRestarts{original: map[string]types.UID{"a": "a1", "b": "b1"}}
			var err error
			for _, e := range tc.events {
				require.NoError(t, err, "only the last event may be wrong")
				require.False(t, r.done())
				pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: e.name, UID: types.UID(e.uid)}}
				if !e.unmarked {
					pod.Annotations = map[string]string{constants.AnnotationMaintenance: "true"}
				}
				if e.leaving {
					pod.DeletionTimestamp = ptr.To(metav1.Now())
				}
				if e.ready {
					pod.Status.Phase = core.PodRunning
					pod.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
				}
				err = r.observe(pod, e.deleted)
			}
			require.Equal(t, tc.ok, err == nil, "%v", err)
			require.Equal(t, tc.ok, r.done())
		})
	}
}

func restoreDecision(request *api.OpenBaoRestore, action api.RestoreAdministratorDisposition) *api.OpenBaoRestore {
	next := request.DeepCopy()
	if next.Annotations == nil {
		next.Annotations = make(map[string]string)
	}
	next.Annotations[constants.AnnotationRestoreAcknowledge] = string(request.UID) + "/" + string(action)
	return next
}
