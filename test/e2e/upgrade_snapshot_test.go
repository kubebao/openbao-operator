//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/helpers"
)

// snapshotRecovery submits an upgrade whose required snapshot fails, repairs
// the cause and submits it again. The original voters must keep serving until
// a snapshot has succeeded.
type snapshotRecovery struct {
	ctx                        context.Context
	admin                      client.Client
	cfg                        *rest.Config
	original                   *api.OpenBaoCluster
	targetVersion, targetImage string

	serving    servingState
	generation int64        // The generation of the latest edit.
	failed     *batchv1.Job // The snapshot Job of the first request.
}

// servingState holds what an upgrade replaces. Withdrawing a request can also
// change the rollout partition, which does not affect the running voters.
type servingState struct {
	template corev1.PodTemplateSpec
	config   map[string]string
	voters   map[string]types.UID
}

func beginSnapshotRecovery(ctx context.Context, admin client.Client, cfg *rest.Config, original *api.OpenBaoCluster, targetVersion, targetImage string) *snapshotRecovery {
	GinkgoHelper()
	r := &snapshotRecovery{ctx: ctx, admin: admin, cfg: cfg, original: original, targetVersion: targetVersion, targetImage: targetImage}
	r.serving, _ = r.readServing(Default)
	return r
}

func (r *snapshotRecovery) get(g Gomega, name string, obj client.Object) {
	GinkgoHelper()
	g.Expect(r.admin.Get(r.ctx, client.ObjectKey{Namespace: r.original.Namespace, Name: name}, obj)).To(Succeed())
}

func (r *snapshotRecovery) readServing(g Gomega) (servingState, []corev1.Pod) {
	GinkgoHelper()
	pool, config, pods := &appsv1.StatefulSet{}, &corev1.ConfigMap{}, &corev1.PodList{}
	r.get(g, r.original.Name, pool)
	r.get(g, r.original.Name+"-config", config)
	g.Expect(r.admin.List(r.ctx, pods, client.InNamespace(r.original.Namespace))).To(Succeed())
	var voters []corev1.Pod
	for i := range pods.Items {
		if metav1.IsControlledBy(&pods.Items[i], pool) {
			voters = append(voters, pods.Items[i])
		}
	}
	return servingState{template: pool.Spec.Template, config: config.Data, voters: podUIDs(voters)}, voters
}

func (r *snapshotRecovery) expectOriginalServing(g Gomega) {
	GinkgoHelper()
	current, _ := r.readServing(g)
	Expect(current).To(Equal(r.serving), "the serving template, configuration or voters changed without a successful snapshot")
}

func (r *snapshotRecovery) readCluster(g Gomega) *api.OpenBaoCluster {
	GinkgoHelper()
	c := &api.OpenBaoCluster{}
	r.get(g, r.original.Name, c)
	Expect(c.UID).To(Equal(r.original.UID))
	Expect(c.Generation).To(Equal(r.generation))
	return c
}

func (r *snapshotRecovery) editVersion(version, image string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		c := &api.OpenBaoCluster{}
		r.get(g, r.original.Name, c)
		before := c.DeepCopy()
		c.Spec.Version, c.Spec.Image = version, image
		g.Expect(r.admin.Patch(r.ctx, c, client.MergeFrom(before))).To(Succeed())
		r.generation = c.Generation
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) jobName() string {
	return fmt.Sprintf("pre-upgrade-backup-%s-gen%d", r.original.Name, r.generation)
}

func (r *snapshotRecovery) requestSnapshot() {
	GinkgoHelper()
	r.editVersion(r.targetVersion, r.targetImage)
	r.failed = &batchv1.Job{}
	Eventually(func(g Gomega) {
		r.get(g, r.jobName(), r.failed)
		g.Expect(r.failed.Status.Failed).To(BeNumerically(">", 0))
		r.expectBlocked(g)
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// expectBlocked requires the reservation for the original Job while nothing
// that serves has changed.
func (r *snapshotRecovery) expectBlocked(g Gomega) *batchv1.Job {
	GinkgoHelper()
	r.expectOriginalServing(g)
	c := r.readCluster(g)
	Expect(c.Status.Upgrade).To(BeNil())
	Expect(c.Status.CurrentVersion).To(Equal(r.original.Spec.Version))
	g.Expect(c.Status.OperationLock).NotTo(BeNil())
	g.Expect(c.Status.OperationLock.Operation).To(Equal(api.ClusterOperationUpgrade))
	reserved := c.Status.RollingPreparation()
	g.Expect(reserved).NotTo(BeNil())
	g.Expect(reserved.SnapshotJob).To(Equal(r.failed.Name))
	g.Expect(reserved.SnapshotUID).To(Equal(string(r.failed.UID)))
	Expect(reserved.SnapshotComplete).To(BeFalse())
	job := &batchv1.Job{}
	r.get(g, r.failed.Name, job)
	Expect(job.UID).To(Equal(r.failed.UID))
	Expect(checkJobOwner(job, r.original)).To(Succeed())
	Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil(), "the failed snapshot must stay until the request is withdrawn")
	return job
}

func (r *snapshotRecovery) awaitSnapshotFailure() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		job := r.expectBlocked(g)
		g.Expect(kube.JobTerminalCondition(job)).To(Equal(batchv1.JobFailed))
		Expect(job.Status.Failed).To(BeNumerically(">", 1), "the Job must have retried its Pod")
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) repairBackupPolicy() {
	GinkgoHelper()
	const repaired = `path "sys/storage/raft/snapshot" { capabilities = ["read"] }`
	labels := map[string]string{"openbao.org/cluster": r.original.Name, "openbao.org/component": "backup"}
	address, err := helpers.ResolveActiveOpenBaoAddress(r.ctx, r.admin, r.original.Namespace, r.original.Name)
	Expect(err).NotTo(HaveOccurred())
	phase, err := helpers.RunMutationViaJWT(r.ctx, r.admin, r.original.Namespace, r.original.Spec.Image, address, "default", e2eAdminRoleName, labels,
		"bao policy write openbao-operator-backup - <<'EOF'\n"+repaired+"\nEOF")
	Expect(err).NotTo(HaveOccurred())
	// A lost reply can follow a committed write. Retry only the read.
	Eventually(func(g Gomega) {
		current, err := helpers.RunCommandViaJWT(r.ctx, r.cfg, r.admin, r.original.Namespace, r.original.Spec.Image, address, "default", e2eAdminRoleName, labels, "bao policy read openbao-operator-backup")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(current)).To(Equal(repaired), "repair executor finished in phase %s", phase)
		r.expectBlocked(g)
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// The public outcome can be recorded before the controller retires its
// checkpoint and lock.
func expectSettled(g Gomega, c *api.OpenBaoCluster, version string, outcome api.UpgradeOutcome) {
	GinkgoHelper()
	g.Expect(c.Status.ObservedGeneration).To(Equal(c.Generation))
	g.Expect(c.Status.CurrentVersion).To(Equal(version))
	g.Expect(c.Status.Phase).To(Equal(api.ClusterPhaseRunning))
	g.Expect(c.Status.OperationLock).To(BeNil())
	g.Expect(c.Status.Upgrade).To(BeNil())
	g.Expect(c.Status.RollingPreparation()).To(BeNil())
	g.Expect(c.Status.LastUpgrade).NotTo(BeNil())
	g.Expect(c.Status.LastUpgrade.Outcome).To(Equal(outcome))
}

func (r *snapshotRecovery) withdrawUpgrade() {
	GinkgoHelper()
	r.editVersion(r.original.Spec.Version, r.original.Spec.Image)
	Eventually(func(g Gomega) {
		r.expectOriginalServing(g)
		expectSettled(g, r.readCluster(g), r.original.Spec.Version, api.UpgradeCancelled)
		job := &batchv1.Job{}
		if err := r.admin.Get(r.ctx, client.ObjectKeyFromObject(r.failed), job); !apierrors.IsNotFound(err) {
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(job.Spec.TTLSecondsAfterFinished).NotTo(BeNil(), "the failed snapshot must be released for cleanup")
		}
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) resubmitUpgrade() {
	GinkgoHelper()
	r.editVersion(r.targetVersion, r.targetImage)
	Expect(r.jobName()).NotTo(Equal(r.failed.Name))
	// Read what serves before the Job. A rollout that starts without a
	// snapshot is then visible even if the Job succeeds a moment later.
	Eventually(func(g Gomega) {
		current, _ := r.readServing(g)
		job := &batchv1.Job{}
		err := r.admin.Get(r.ctx, client.ObjectKey{Namespace: r.original.Namespace, Name: r.jobName()}, job)
		if succeeded := err == nil && kube.JobTerminalCondition(job) == batchv1.JobComplete; !succeeded {
			Expect(client.IgnoreNotFound(err)).To(Succeed())
			Expect(current).To(Equal(r.serving), "the rollout started before its snapshot succeeded")
			g.Expect(succeeded).To(BeTrue(), "waiting for the snapshot Job")
		}
		Expect(checkJobOwner(job, r.original)).To(Succeed())
	}, 20*time.Minute, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) awaitSuccessfulRollout() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		c := r.readCluster(g)
		if c.Status.Upgrade != nil {
			Expect(c.Status.Upgrade.PreUpgradeSnapshotJobName).To(Equal(r.jobName()))
		}
		expectSettled(g, c, r.targetVersion, api.UpgradeSucceeded)
		current, pods := r.readServing(g)
		g.Expect(pods).To(HaveLen(int(r.original.Spec.Replicas)))
		for i := range pods {
			g.Expect(current.voters[pods[i].Name]).NotTo(Equal(r.serving.voters[pods[i].Name]), "a voter was not replaced")
			g.Expect(isPodReady(&pods[i])).To(BeTrue())
			helpers.ExpectOpenBaoPodVersion(g, pods[i], r.targetVersion)
		}
	}, 30*time.Minute, 10*time.Second).Should(Succeed())
}
