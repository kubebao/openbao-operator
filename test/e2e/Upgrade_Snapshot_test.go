//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/helpers"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
)

type snapshotRecovery struct {
	ctx                        context.Context
	admin                      client.WithWatch
	cfg                        *rest.Config
	original                   *api.OpenBaoCluster
	targetVersion, targetImage string
	run                        *journey.Execution

	serving                  *appsv1.StatefulSet
	config                   *corev1.ConfigMap
	configs                  *objectHistory[*corev1.ConfigMap]
	clusters                 *objectHistory[*api.OpenBaoCluster]
	failed, retry            *journey.SnapshotAttempt
	failedUID, successfulUID types.UID
	evidence                 journey.SnapshotEvidence
}

func beginSnapshotRecovery(ctx context.Context, admin client.Client, cfg *rest.Config, original *api.OpenBaoCluster, targetVersion, targetImage string) *snapshotRecovery {
	GinkgoHelper()
	observer, err := client.NewWithWatch(cfg, client.Options{Scheme: admin.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	r := &snapshotRecovery{ctx: ctx, admin: observer, cfg: cfg, original: original, targetVersion: targetVersion, targetImage: targetImage}
	r.run = beginJourney(string(original.UID), r.verifyRecovery)
	return r
}

func (r *snapshotRecovery) verifyRecovery() error {
	return r.evidence.Verify(r.failed, r.retry)
}

func (r *snapshotRecovery) tenantKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: r.original.Namespace, Name: name}
}

func (r *snapshotRecovery) readClusterGeneration(g Gomega, generation int64) *api.OpenBaoCluster {
	GinkgoHelper()
	c := &api.OpenBaoCluster{}
	g.Expect(r.admin.Get(r.ctx, r.tenantKey(r.original.Name), c)).To(Succeed())
	Expect(c.UID).To(Equal(r.original.UID))
	Expect(c.Generation).To(Equal(generation))
	Expect(c.DeletionTimestamp).To(BeNil())
	return c
}

// Arm both watches before the edit. Withdrawal can legitimately change
// the partition, so take a fresh serving baseline for the second request.
func (r *snapshotRecovery) armSnapshotWatches(generation int64) *journey.SnapshotAttempt {
	GinkgoHelper()
	cluster := r.readClusterGeneration(Default, generation)
	serving := &appsv1.StatefulSet{}
	Expect(r.admin.Get(r.ctx, r.tenantKey(cluster.Name), serving)).To(Succeed())
	Expect(serving.UID).NotTo(BeZero())
	Expect(metav1.IsControlledBy(serving, cluster)).To(BeTrue())
	if r.serving != nil {
		Expect(serving.UID).To(Equal(r.serving.UID))
	}
	r.serving = serving
	ids := r.servingVoterUIDs(Default, false)
	if r.evidence.Before == nil {
		r.evidence.Before = ids
	} else {
		Expect(ids).To(Equal(r.evidence.Before))
	}
	r.config = &corev1.ConfigMap{}
	Expect(r.admin.Get(r.ctx, r.tenantKey(cluster.Name+"-config"), r.config)).To(Succeed())
	var err error
	r.configs, err = watchObject(r.ctx, r.admin, r.config, &corev1.ConfigMapList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.configs.stopWatching)
	r.clusters, err = watchObject(r.ctx, r.admin, cluster, &api.OpenBaoClusterList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(r.clusters.stopWatching)
	return &journey.SnapshotAttempt{ClusterUID: cluster.UID, PoolUID: serving.UID, Generation: generation + 1, From: r.original.Spec.Version, Target: r.targetVersion,
		Voters: r.original.Spec.Replicas, JobName: fmt.Sprintf("pre-upgrade-backup-%s-gen%d", cluster.Name, generation+1)}
}

func (r *snapshotRecovery) servingVoterUIDs(g Gomega, requireReady bool) []types.UID {
	GinkgoHelper()
	list := &corev1.PodList{}
	g.Expect(r.admin.List(r.ctx, list, client.InNamespace(r.original.Namespace))).To(Succeed())
	ids := make([]types.UID, r.original.Spec.Replicas)
	for i := range list.Items {
		pod := &list.Items[i]
		for ordinal := range ids {
			if pod.Name != fmt.Sprintf("%s-%d", r.original.Name, ordinal) {
				continue
			}
			g.Expect(metav1.IsControlledBy(pod, r.serving)).To(BeTrue())
			g.Expect(pod.DeletionTimestamp).To(BeNil())
			if requireReady {
				g.Expect(isPodReady(pod)).To(BeTrue())
				helpers.ExpectOpenBaoPodVersion(g, *pod, r.targetVersion)
			}
			ids[ordinal] = pod.UID
		}
	}
	g.Expect(ids).NotTo(ContainElement(types.UID("")))
	return ids
}

// A StatefulSet spec write advances generation. Replacing a Pod retires
// its UID forever. Read both after observing the Job at the boundary.
func (r *snapshotRecovery) expectUnchangedServing(afterSuccess bool) {
	GinkgoHelper()
	sts := &appsv1.StatefulSet{}
	Expect(r.admin.Get(r.ctx, r.tenantKey(r.original.Name), sts)).To(Succeed())
	Expect(sts.UID).To(Equal(r.serving.UID))
	Expect(sts.DeletionTimestamp).To(BeNil())
	if afterSuccess {
		Expect(sts.Generation).To(Equal(r.serving.Generation), "inconclusive snapshot precedence: publication won the post-success read")
	} else {
		Expect(sts.Generation).To(Equal(r.serving.Generation), "the serving partition or template changed during failed preparation")
	}
	ids := r.servingVoterUIDs(Default, false)
	Expect(ids).To(Equal(r.evidence.Before), "expected the original voters at the snapshot boundary")
	if afterSuccess {
		r.evidence.Protected = ids
	}
	mounted := &corev1.ConfigMap{}
	Expect(r.admin.Get(r.ctx, client.ObjectKeyFromObject(r.config), mounted)).To(Succeed())
	Expect(r.configs.through(r.ctx, mounted, func(c *corev1.ConfigMap) error {
		if !maps.Equal(c.Data, r.config.Data) {
			return fmt.Errorf("serving configuration changed during snapshot preparation")
		}
		return nil
	})).To(Succeed())
}

// Each retry gets a fresh read and a resource-version precondition. Only
// a rejected conflict can be retried without resolving delivery first.
func (r *snapshotRecovery) editUpgradeTarget(action journey.Action, prior int64, version, image string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var c *api.OpenBaoCluster
		if action == journey.WithdrawUpgrade {
			c, _ = r.expectBlockedSnapshot(g)
		} else {
			c = r.readClusterGeneration(g, prior)
			Expect(c.Status.RollingPreparation()).To(BeNil())
			Expect(c.Status.ActiveUpgrade()).To(BeNil())
			Expect(c.Spec.Version).To(Equal(r.original.Spec.Version))
		}
		Expect(c.Status.Upgrade).To(BeNil())
		before := c.DeepCopy()
		c.Spec.Version, c.Spec.Image = version, image
		Expect(r.run.Permit(action, string(c.UID))).To(Succeed())
		err := r.admin.Patch(r.ctx, c, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
		if err != nil {
			GinkgoWriter.Printf("checking delivery of %s at generation %d\n", action, prior)
			c = r.readClusterGeneration(Default, prior+1)
		}
		Expect(c.Generation).To(Equal(prior + 1))
		Expect(c.Spec.Version).To(Equal(version))
		Expect(c.Spec.Image).To(Equal(image))
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) requireReservation(c *api.OpenBaoCluster) {
	GinkgoHelper()
	Expect(c.Status.Upgrade).To(BeNil())
	p := c.Status.RollingPreparation()
	Expect(p).NotTo(BeNil())
	Expect(p.SnapshotJob).To(Equal(r.failed.JobName))
	Expect(p.SnapshotUID).To(Equal(string(r.failedUID)))
	Expect(p.SnapshotComplete || p.SnapshotStopping).To(BeFalse())
	Expect(p.PoolUID).To(Equal(string(r.serving.UID)))
	Expect(c.Status.ActiveUpgrade()).NotTo(BeNil())
	Expect(c.Status.ActiveUpgrade().ExecutionID).To(Equal(p.Attempt))
}

func (r *snapshotRecovery) readSnapshotJob(g Gomega, attempt *journey.SnapshotAttempt, uid *types.UID, want journey.SnapshotState) *batchv1.Job {
	GinkgoHelper()
	j := &batchv1.Job{}
	g.Expect(r.admin.Get(r.ctx, r.tenantKey(attempt.JobName), j)).To(Succeed())
	Expect(j.UID).NotTo(BeZero())
	Expect(j.DeletionTimestamp).To(BeNil())
	Expect(j.Namespace).To(Equal(r.original.Namespace))
	Expect(j.Name).To(Equal(attempt.JobName))
	Expect(validateManagedLifecycleJobOwnerProof(j, r.original)).To(Succeed())
	Expect(j.Labels).To(HaveKeyWithValue("openbao.org/backup-type", "pre-upgrade"))
	Expect(j.Spec.BackoffLimit).To(HaveValue(Equal(int32(3))))
	if *uid == "" {
		*uid = j.UID
	}
	Expect(j.UID).To(Equal(*uid))
	state, err := journey.SnapshotJobState(j.Status)
	Expect(err).NotTo(HaveOccurred())
	g.Expect(state).To(Equal(want))
	return j
}

func (r *snapshotRecovery) requestSnapshot() {
	GinkgoHelper()
	r.failed = r.armSnapshotWatches(r.original.Generation)
	r.editUpgradeTarget(journey.RequestUpgrade, r.original.Generation, r.targetVersion, r.targetImage)
	Eventually(func(g Gomega) {
		r.evidence.Retrying = r.readSnapshotJob(g, r.failed, &r.failedUID, journey.SnapshotRetrying)
		c := r.readClusterGeneration(g, r.failed.Generation)
		g.Expect(c.Status.RollingPreparation()).NotTo(BeNil())
		g.Expect(c.Status.RollingPreparation().SnapshotUID).NotTo(BeEmpty())
		r.requireReservation(c)
		g.Expect(c.Status.OperationLock).NotTo(BeNil())
		g.Expect(c.Status.OperationLock.Operation).To(Equal(api.ClusterOperationUpgrade))
		Expect(r.clusters.through(r.ctx, c, r.failed.ObserveCluster)).To(Succeed())
		r.expectUnchangedServing(false)
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) expectBlockedSnapshot(g Gomega) (*api.OpenBaoCluster, *batchv1.Job) {
	GinkgoHelper()
	job := r.readSnapshotJob(g, r.failed, &r.failedUID, journey.SnapshotFailed)
	Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())
	r.expectUnchangedServing(false)
	c := r.readClusterGeneration(g, r.failed.Generation)
	r.requireReservation(c)
	Expect(c.Status.CurrentVersion).To(Equal(r.original.Spec.Version))
	Expect(r.clusters.through(r.ctx, c, r.failed.ObserveCluster)).To(Succeed())
	return c, job
}

func (r *snapshotRecovery) awaitSnapshotFailure() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		_, job := r.expectBlockedSnapshot(g)
		pods := &corev1.PodList{}
		g.Expect(r.admin.List(r.ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name})).To(Succeed())
		r.evidence.Failed, r.evidence.Executors = job, pods.Items
		g.Expect(journey.RetriedSnapshot(job, pods.Items)).To(BeTrue(), "need two executor Pods owned by the failed Job")
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func policyWriteCommand(policyName, policy string) string {
	return fmt.Sprintf(`
cat <<'EOF' >/tmp/policy.hcl
%s
EOF
bao policy write %s /tmp/policy.hcl
`, policy, policyName)
}

func (r *snapshotRecovery) repairBackupPolicy() {
	GinkgoHelper()
	const policy = `path "sys/storage/raft/snapshot" { capabilities = ["read"] }`
	labels := map[string]string{"openbao.org/cluster": r.original.Name, "openbao.org/component": "backup"}
	unknown := false
	Eventually(func(g Gomega) {
		address, err := helpers.ResolveActiveOpenBaoAddress(r.ctx, r.admin, r.original.Namespace, r.original.Name)
		g.Expect(err).NotTo(HaveOccurred())
		command := func(cmd string) (string, error) {
			return helpers.RunCommandViaJWT(r.ctx, r.cfg, r.admin, r.original.Namespace, r.original.Spec.Image, address, "default", e2eAdminRoleName, labels, cmd)
		}
		if unknown {
			current, err := command("bao policy read openbao-operator-backup")
			g.Expect(err).NotTo(HaveOccurred())
			if strings.Contains(current, policy) {
				return
			}
			Expect(current).To(ContainSubstring("sys/health"), "unresolved policy write")
		}
		c, _ := r.expectBlockedSnapshot(g)
		Expect(r.run.Permit(journey.RepairPolicy, string(c.UID))).To(Succeed())
		_, err = command(policyWriteCommand("openbao-operator-backup", policy))
		unknown = err != nil
		g.Expect(err).NotTo(HaveOccurred())
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	Eventually(func(g Gomega) { _, r.evidence.AfterRepair = r.expectBlockedSnapshot(g) }, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (r *snapshotRecovery) withdrawUpgrade() {
	GinkgoHelper()
	r.editUpgradeTarget(journey.WithdrawUpgrade, r.failed.Generation, r.original.Spec.Version, r.original.Spec.Image)
	withdrawn := r.failed.Generation + 1
	Eventually(func(g Gomega) {
		c := r.readClusterGeneration(g, withdrawn)
		g.Expect(c.Status.ObservedGeneration).To(Equal(withdrawn))
		g.Expect(c.Status.OperationLock).To(BeNil())
		g.Expect(c.Status.RollingPreparation()).To(BeNil())
		g.Expect(c.Status.CurrentVersion).To(Equal(r.original.Spec.Version))
		g.Expect(c.Status.Upgrade).To(BeNil())
		g.Expect(c.Status.Phase).To(Equal(api.ClusterPhaseRunning))
		job := r.readSnapshotJob(g, r.failed, &r.failedUID, journey.SnapshotFailed)
		g.Expect(job.Spec.TTLSecondsAfterFinished).NotTo(BeNil())
		r.evidence.Released = job
		Expect(r.servingVoterUIDs(Default, false)).To(Equal(r.evidence.Before))
		Expect(r.clusters.through(r.ctx, c, r.failed.ObserveCluster)).To(Succeed())
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	r.clusters.stopWatching()
	r.configs.stopWatching()
}

func (r *snapshotRecovery) resubmitUpgrade() {
	GinkgoHelper()
	withdrawn := r.failed.Generation + 1
	r.retry = r.armSnapshotWatches(withdrawn)
	r.editUpgradeTarget(journey.RetryUpgrade, withdrawn, r.targetVersion, r.targetImage)
	Eventually(func(g Gomega) {
		job := r.readSnapshotJob(g, r.retry, &r.successfulUID, journey.SnapshotSucceeded)
		r.evidence.Successful = job
		Expect(job.UID).NotTo(Equal(r.failedUID))
		Expect(job.Annotations).NotTo(HaveKey("openbao.org/backup-key"))
	}, 20*time.Minute, framework.DefaultPollInterval).Should(Succeed())
	r.expectUnchangedServing(true)
	r.configs.stopWatching()
}

func (r *snapshotRecovery) awaitSuccessfulRollout() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		c := r.readClusterGeneration(g, r.retry.Generation)
		Expect(r.clusters.through(r.ctx, c, r.retry.ObserveCluster)).To(Succeed())
		g.Expect(c.Status.OperationLock).To(BeNil())
		g.Expect(c.Status.CurrentVersion).To(Equal(r.targetVersion))
		g.Expect(c.Status.Upgrade).To(BeNil())
		g.Expect(c.Status.Phase).To(Equal(api.ClusterPhaseRunning))
		if degraded := meta.FindStatusCondition(c.Status.Conditions, string(api.ConditionDegraded)); degraded != nil {
			g.Expect(degraded.Message).NotTo(ContainSubstring("without openbao.org/backup-key"), "scheduled backup manager must ignore successful pre-upgrade snapshot Jobs")
		}
		r.evidence.Replaced = r.servingVoterUIDs(g, true)
		for _, id := range r.evidence.Replaced {
			g.Expect(slices.Contains(r.evidence.Before, id)).To(BeFalse(), "a voter was not replaced")
		}
	}, 30*time.Minute, 10*time.Second).Should(Succeed())
	r.clusters.stopWatching()
}
