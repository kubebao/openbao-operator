//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"testing"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8swait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// This observation belongs to an existing target. Disposable targets have
// different cleanup rules and do not require administrator acknowledgement.
type observedRestore struct {
	c        client.WithWatch
	step     *journey.BackupStep
	start    journey.RestoreStart
	source   *api.OpenBaoCluster
	request  *api.OpenBaoRestore
	uid      types.UID
	before   []core.Pod
	pods     *journey.RestartPods
	recovery *journey.Recovery
	requests *objectHistory[*api.OpenBaoRestore]
	clusters *objectHistory[*api.OpenBaoCluster]
}

func submitObservedRestore(ctx context.Context, c client.WithWatch, step *journey.BackupStep, source *api.OpenBaoCluster, request *api.OpenBaoRestore) *observedRestore {
	GinkgoHelper()
	r := &observedRestore{c: c, step: step, source: source, request: request}
	live, pods, err := r.originalPods(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(idleBackupSource(live)).To(Succeed())
	Expect(step.Submit(live, request)).To(Succeed())
	Expect(c.Create(ctx, request)).To(Succeed())
	Expect(request.UID).NotTo(BeEmpty())
	r.uid, r.source, r.before = request.UID, live, pods.Items
	r.start = journey.RestoreStart{Target: live.UID, Generation: request.Generation}
	r.requests, err = watchObject(ctx, c, request, &api.OpenBaoRestoreList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.requests.stopWatching)
	return r
}

func (r *observedRestore) awaitRunning(ctx context.Context) {
	GinkgoHelper()
	live, err := r.watchPrepared(ctx)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.clusters.stopWatching)
	Expect(r.observeReservation(live)).To(Succeed())
}

// The reservation watch belongs to the entire restore. The preparation
// wait and both controller restart guards cancel their own contexts.
func (r *observedRestore) watchPrepared(ctx context.Context) (*api.OpenBaoCluster, error) {
	wait, cancel := context.WithTimeout(ctx, framework.DefaultLongWaitTimeout)
	defer cancel()
	if err := r.requests.until(wait, r.start.Prepared, r.start.Observe); err != nil {
		return nil, err
	}
	live := &api.OpenBaoCluster{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(r.source), live); err != nil {
		return nil, err
	}
	var err error
	r.clusters, err = watchObject(ctx, r.c, live, &api.OpenBaoClusterList{})
	return live, err
}

// A Running observation can precede the claim. It does not establish
// that the controller was replaced during snapshot transfer.
func (r *observedRestore) checkExecution(ctx context.Context) error {
	request := &api.OpenBaoRestore{}
	if err := r.c.Get(ctx, r.requests.key, request); err != nil {
		return err
	}
	if err := r.requests.through(ctx, request, r.start.Observe); err != nil {
		return err
	}
	live := &api.OpenBaoCluster{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(r.source), live); err != nil {
		return err
	}
	if err := r.clusters.through(ctx, live, r.observeReservation); err != nil {
		return err
	}
	if live.Annotations[constants.AnnotationRestoreHold] == "" && (request.Status.Execution == nil || request.Status.Execution.Stage != api.RestoreExecutionStagePrepared) {
		return fmt.Errorf("missing restore hold after preparation")
	}
	return nil
}

func (r *observedRestore) observeReservation(c *api.OpenBaoCluster) error {
	if c.Generation != r.source.Generation {
		return fmt.Errorf("restore target generation changed")
	}
	if err := r.step.Source().CheckCurrent(c); err != nil {
		return err
	}
	return r.start.ObserveReservation(c, r.request)
}

func (r *observedRestore) restartController(ctx context.Context, action journey.Action, check func(context.Context) error) {
	GinkgoHelper()
	guards := controllerRestartGuards{
		BeforePatch: func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			return r.step.Permit(action, string(r.source.UID))
		},
		AfterReplacement: check,
	}
	_, err := restartControllerDeploymentWithGuards(ctx, r.c, operatorNamespace, guards)
	Expect(err).NotTo(HaveOccurred())
}

func (r *observedRestore) awaitHold(ctx context.Context) {
	GinkgoHelper()
	request := r.request
	Expect(request.UID).To(Equal(r.uid))
	waitForHeldRestore(ctx, r.c, request)
	Expect(r.requests.through(ctx, request, r.start.Observe)).To(Succeed())
	Expect(r.start.Prepared()).To(BeTrue())
	claim := request.Status.SubmissionClaim
	var target *core.Pod
	for i := range r.before {
		if r.before[i].Name == claim.TargetPodName {
			target = &r.before[i]
		}
	}
	job := &batch.Job{}
	Expect(r.c.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Status.Execution.JobName}, job)).To(Succeed())
	c, pods, err := r.originalPods(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(r.clusters.through(ctx, c, r.observeReservation)).To(Succeed())
	r.recovery, err = r.step.Hold(request, c, job, pods.Items, r.pods, target)
	Expect(err).NotTo(HaveOccurred())
}

// Capture the original set before Create. Recheck the desired counts, live
// StatefulSet owners and Pod UIDs while held and before authorizing Resume.
func (r *observedRestore) originalPods(ctx context.Context) (*api.OpenBaoCluster, *core.PodList, error) {
	var sets apps.StatefulSetList
	var pods core.PodList
	if err := r.c.List(ctx, &sets, client.InNamespace(r.source.Namespace)); err != nil {
		return nil, nil, err
	}
	if err := r.c.List(ctx, &pods, client.InNamespace(r.source.Namespace)); err != nil {
		return nil, nil, err
	}
	live := &api.OpenBaoCluster{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(r.source), live); err != nil {
		return nil, nil, err
	}
	if live.UID != r.source.UID || live.DeletionTimestamp != nil {
		return nil, nil, fmt.Errorf("lost restore target %s", r.source.Name)
	}
	current, err := journey.CaptureRestartPods(live, sets.Items, pods.Items)
	if err != nil {
		return nil, nil, err
	}
	if r.pods == nil {
		r.pods = current
	} else if live.Generation != r.source.Generation || !maps.Equal(current.Original, r.pods.Original) {
		return nil, nil, fmt.Errorf("restore target generation or original Pods changed")
	}
	return live, &pods, nil
}

func (r *observedRestore) readRequest(ctx context.Context) error {
	current := &api.OpenBaoRestore{}
	if err := r.c.Get(ctx, r.requests.key, current); err != nil {
		return err
	}
	if err := r.requests.through(ctx, current, r.recovery.ObserveRequest); err != nil {
		return err
	}
	*r.request = *current
	return nil
}

func (r *observedRestore) readTarget(ctx context.Context) error {
	live := &api.OpenBaoCluster{}
	if err := r.c.Get(ctx, r.clusters.key, live); err != nil {
		return err
	}
	return r.clusters.through(ctx, live, r.recovery.ObserveCluster)
}

func (r *observedRestore) checkHold(ctx context.Context) error {
	if err := r.readRequest(ctx); err != nil {
		return err
	}
	if err := r.readTarget(ctx); err != nil {
		return err
	}
	return r.recovery.CheckReleaseOrder()
}

// This exercises healthy local nodes. It does not qualify process fencing
// on an unreachable node. Watch each history from before acknowledgement. Delivery order across
// resource kinds cannot prove the order of controller writes. The restore
// package checks those dependencies at each write in its recovery tests.
func (r *observedRestore) resume(ctx context.Context) {
	GinkgoHelper()
	_, pods, err := r.originalPods(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(pods.ResourceVersion).NotTo(BeEmpty())
	// Seed the watch with readiness at the same LIST version. An original
	// peer can be unavailable even if no subsequent event mentions it.
	for i := range pods.Items {
		Expect(r.pods.Observe(&pods.Items[i], false)).To(Succeed())
	}
	stream, err := r.c.Watch(ctx, &core.PodList{}, client.InNamespace(r.source.Namespace),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: pods.ResourceVersion}})
	Expect(err).NotTo(HaveOccurred())
	defer stream.Stop()
	Expect(r.checkHold(ctx)).To(Succeed())
	resume := restoreDecision(r.request, "Resume")
	Expect(r.step.Permit(journey.ResumeRestore, string(r.source.UID))).To(Succeed())
	Expect(r.c.Patch(ctx, resume, client.MergeFromWithOptions(r.request, client.MergeFromWithOptimisticLock{}))).To(Succeed())
	r.recovery.ResumeSent()

	wait, cancel := context.WithTimeout(ctx, framework.DefaultLongWaitTimeout)
	defer cancel()
	Expect(r.requests.until(wait, r.recovery.RestartRecorded, r.recovery.ObserveRequest)).To(Succeed())
	Expect(awaitManagedReplacements(wait, stream, r.pods)).To(Succeed())
	Expect(r.requests.until(wait, r.recovery.RestartComplete, r.recovery.ObserveRequest)).To(Succeed())
	// Drain the request and target histories through fresh reads. A pending
	// disposition can take another pass. A broken history is terminal.
	Expect(k8swait.PollUntilContextTimeout(wait, framework.DefaultPollInterval, framework.DefaultWaitTimeout, true, func(ctx context.Context) (bool, error) {
		err := r.checkHold(ctx)
		return r.recovery.Released(), err
	})).To(Succeed())
	var current core.PodList
	Expect(r.c.List(ctx, &current, client.InNamespace(r.source.Namespace))).To(Succeed())
	Expect(r.pods.CheckReady(current.Items)).To(Succeed())
	verifyReleaseAndDelete(ctx, r.c, r.request)
}

func awaitManagedReplacements(ctx context.Context, stream watch.Interface, pods *journey.RestartPods) error {
	for !pods.Ready() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for replacement Pods: %w", ctx.Err())
		case e, ok := <-stream.ResultChan():
			if !ok {
				return fmt.Errorf("Pod watch closed before every replacement became Ready")
			}
			if e.Type == watch.Bookmark {
				continue
			}
			pod, ok := e.Object.(*core.Pod)
			if !ok || (e.Type != watch.Modified && e.Type != watch.Deleted && e.Type != watch.Added) {
				return fmt.Errorf("unexpected Pod watch event %s for %T", e.Type, e.Object)
			}
			if err := pods.Observe(pod, e.Type == watch.Deleted); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestE2EFixtureRestoreWatchLifetime(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	target := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "tenant", UID: "target-uid", ResourceVersion: "initial"}}
	request := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: "tenant", UID: "request-uid", ResourceVersion: "prepared", Generation: 1}}
	request.Status.Phase = api.RestorePhaseRunning
	request.Status.Execution = &api.RestoreExecutionStatus{OperationID: string(request.UID), TargetUID: target.UID, Stage: api.RestoreExecutionStagePrepared, JobName: "restore-job"}
	request.Status.Conditions = []metav1.Condition{{Type: "RestoreConfigurationReady", Status: metav1.ConditionTrue, Reason: "Ready", ObservedGeneration: 1}}
	requests, targets := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
	defer requests.Stop()
	defer targets.Stop()
	requests.Modify(request)
	var watchCtx context.Context
	admin := fake.NewClientBuilder().WithScheme(scheme).WithObjects(target).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(ctx context.Context, _ client.WithWatch, obj client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			require.IsType(t, &api.OpenBaoClusterList{}, obj)
			require.Nil(t, watchCtx, "the target watch must not restart")
			watchCtx = ctx
			return targets, nil
		},
	}).Build()
	r := &observedRestore{c: admin, source: target, start: journey.RestoreStart{Target: target.UID, Generation: 1},
		requests: &objectHistory[*api.OpenBaoRestore]{stream: requests, uid: request.UID, key: client.ObjectKeyFromObject(request), version: "created"}}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	live, err := r.watchPrepared(ctx)
	require.NoError(t, err)
	require.NotNil(t, watchCtx)
	var versions []string
	observe := func(c *api.OpenBaoCluster) error { versions = append(versions, c.ResourceVersion); return nil }
	for range 2 {
		guard, cancel := context.WithCancel(ctx)
		err = r.clusters.through(guard, live, observe)
		cancel()
		require.NoError(t, err)
	}
	// The guards can see the same version throughout the hold. Release
	// needs the first new event after the second guard has returned.
	require.NoError(t, watchCtx.Err())
	released := live.DeepCopy()
	released.ResourceVersion = "released"
	targets.Modify(released)
	require.NoError(t, r.clusters.through(ctx, released, observe))
	require.Equal(t, []string{"released"}, versions)
	stop()
	require.ErrorIs(t, watchCtx.Err(), context.Canceled)
}

func TestE2EFixtureResumeAuthority(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, apps.AddToScheme(scheme))
	require.NoError(t, core.AddToScheme(scheme))
	for name, change := range map[string]func(*api.OpenBaoCluster, *apps.StatefulSet){
		"metadata only": nil,
		"deleting pool with unchanged Pods": func(_ *api.OpenBaoCluster, s *apps.StatefulSet) {
			s.Finalizers = []string{"example.org/hold"}
			s.DeletionTimestamp = ptr.To(metav1.Now())
		},
		"replacement pool": func(_ *api.OpenBaoCluster, s *apps.StatefulSet) { s.UID = "replacement-set" },
		"changed desired readers": func(c *api.OpenBaoCluster, _ *apps.StatefulSet) {
			c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
		},
		"changed generation": func(c *api.OpenBaoCluster, _ *apps.StatefulSet) { c.Generation++ },
	} {
		t.Run(name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "tenant", UID: "target-uid"}}
			c.Spec.Replicas = 1
			set := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace, UID: "pool-uid",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}}}
			set.Spec.Replicas = ptr.To(int32(1))
			pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "target-0", Namespace: c.Namespace, UID: "voter-uid",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}}
			objects := func() client.WithWatch {
				return fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, set, pod).Build()
			}
			r := &observedRestore{c: objects(), source: c.DeepCopy()}
			_, _, err := r.originalPods(t.Context())
			require.NoError(t, err)
			c.Annotations = map[string]string{"note": "observed"}
			if change != nil {
				change(c, set)
			}
			r.c = objects()
			current, _, err := r.originalPods(t.Context())
			require.Equal(t, change == nil, err == nil, "%v", err)
			if change == nil {
				require.Equal(t, "observed", current.Annotations["note"])
			}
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

func TestE2EFixtureRestoreDecision(t *testing.T) {
	request := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{UID: "restore-owner", ResourceVersion: "18"}}
	for _, action := range []api.RestoreAdministratorDisposition{"Resume", "Abandon"} {
		changed := restoreDecision(request, action)
		require.Nil(t, request.Annotations)
		body, err := client.MergeFromWithOptions(request, client.MergeFromWithOptimisticLock{}).Data(changed)
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"metadata":{"resourceVersion":"18","annotations":{"openbao.org/restore-acknowledge":"restore-owner/%s"}}}`, action), string(body))
	}
}
