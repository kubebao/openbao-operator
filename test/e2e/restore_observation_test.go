//go:build e2e

package e2e

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
)

// This observation belongs to an existing target. Disposable targets have
// different cleanup rules and do not require administrator acknowledgement.
type observedRestore struct {
	c        client.WithWatch
	step     *journey.BackupStep
	source   *api.OpenBaoCluster
	request  *api.OpenBaoRestore
	uid      types.UID
	sets     []apps.StatefulSet
	before   []core.Pod
	pods     *journey.RestartPods
	recovery *journey.Recovery
	requests *objectHistory[*api.OpenBaoRestore]
	clusters *objectHistory[*api.OpenBaoCluster]
}

func submitObservedRestore(ctx context.Context, c client.WithWatch, step *journey.BackupStep, source *api.OpenBaoCluster, request *api.OpenBaoRestore) *observedRestore {
	GinkgoHelper()
	var sets apps.StatefulSetList
	var pods core.PodList
	Expect(c.List(ctx, &sets, client.InNamespace(source.Namespace))).To(Succeed())
	Expect(c.List(ctx, &pods, client.InNamespace(source.Namespace))).To(Succeed())
	live := readBackupSource(ctx, c, source, step.Source())
	population, err := journey.CaptureRestartPods(live, sets.Items, pods.Items)
	Expect(err).NotTo(HaveOccurred())
	Expect(step.Submit(live, request)).To(Succeed())
	Expect(c.Create(ctx, request)).To(Succeed())
	Expect(request.UID).NotTo(BeEmpty())
	return &observedRestore{c: c, step: step, source: live, request: request, uid: request.UID, sets: sets.Items, before: pods.Items, pods: population}
}

func (r *observedRestore) awaitHold(ctx context.Context) {
	GinkgoHelper()
	request := r.request
	Expect(request.UID).To(Equal(r.uid))
	waitForHeldRestore(ctx, r.c, request)
	claim := request.Status.SubmissionClaim
	var target *core.Pod
	for i := range r.before {
		if r.before[i].Name == claim.TargetPodName {
			target = &r.before[i]
		}
	}
	job := &batch.Job{}
	Expect(r.c.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Status.Execution.JobName}, job)).To(Succeed())
	pods := r.originalPods(ctx)
	c := &api.OpenBaoCluster{}
	Expect(r.c.Get(ctx, client.ObjectKeyFromObject(r.source), c)).To(Succeed())
	var err error
	r.recovery, err = r.step.Hold(request, c, job, pods.Items, r.pods, target)
	Expect(err).NotTo(HaveOccurred())
	r.requests, err = watchObject(ctx, r.c, request, &api.OpenBaoRestoreList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.requests.stopWatching)
	r.clusters, err = watchObject(ctx, r.c, c, &api.OpenBaoClusterList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.clusters.stopWatching)
}

func (r *observedRestore) originalPods(ctx context.Context) *core.PodList {
	GinkgoHelper()
	var pods core.PodList
	Expect(r.c.List(ctx, &pods, client.InNamespace(r.source.Namespace))).To(Succeed())
	current, err := journey.CaptureRestartPods(r.source, r.sets, pods.Items)
	Expect(err).NotTo(HaveOccurred(), "could not witness all original Pods before deletion")
	Expect(current.Original).To(Equal(r.pods.Original))
	return &pods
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

// Each live read follows the watched event on a different resource. Do not
// infer that ordering by comparing resource versions across kinds.
func (r *observedRestore) resume(ctx context.Context) {
	GinkgoHelper()
	pods := r.originalPods(ctx)
	Expect(pods.ResourceVersion).NotTo(BeEmpty())
	stream, err := r.c.Watch(ctx, &core.PodList{}, client.InNamespace(r.source.Namespace),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: pods.ResourceVersion}})
	Expect(err).NotTo(HaveOccurred())
	defer stream.Stop()
	Expect(r.checkHold(ctx)).To(Succeed())
	before := r.request.DeepCopy()
	if r.request.Annotations == nil {
		r.request.Annotations = make(map[string]string)
	}
	r.request.Annotations[constants.AnnotationRestoreAcknowledge] = string(r.uid) + "/Resume"
	Expect(r.step.Permit(journey.ResumeRestore, string(r.source.UID))).To(Succeed())
	Expect(r.c.Patch(ctx, r.request, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))).To(Succeed())
	r.recovery.ResumeSent()

	wait, cancel := context.WithTimeout(ctx, framework.DefaultLongWaitTimeout)
	defer cancel()
	Expect(r.requests.until(wait, r.recovery.RestartRecorded, r.recovery.ObserveRequest)).To(Succeed())
	r.originalPods(wait)
	Expect(r.readTarget(wait)).To(Succeed())
	Expect(awaitManagedReplacements(wait, stream, r.pods)).To(Succeed())
	Expect(r.readRequest(wait)).To(Succeed())
	Expect(r.recovery.RestartComplete()).To(BeFalse(), "missed the Ready population before restart completion")
	Expect(r.readTarget(wait)).To(Succeed())
	Expect(r.requests.until(wait, r.recovery.RestartComplete, r.recovery.ObserveRequest)).To(Succeed())
	Expect(r.readTarget(wait)).To(Succeed())
	Expect(r.recovery.StillHeld()).To(BeTrue(), "missed the hold between completion and release")
	Eventually(func() bool {
		Expect(r.checkHold(wait)).To(Succeed())
		return r.recovery.Released()
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(BeTrue())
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
