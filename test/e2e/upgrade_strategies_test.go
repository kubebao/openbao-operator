//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	e2ehelpers "github.com/kubebao/openbao-operator/test/e2e/helpers"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
	"github.com/kubebao/openbao-operator/test/utils"
)

// === Shared Helpers ===

const (
	upgradeActionAnnotationKey = "openbao.org/upgrade-action"
	upgradeRunIDAnnotationKey  = "openbao.org/upgrade-run-id"
	e2eAdminPolicyName         = "e2e-admin"
	e2eAdminRoleName           = "e2e-admin"
)

func ptrTo[T any](v T) *T {
	return &v
}

func dumpKubectlOutput(args ...string) {
	cmd := exec.Command("kubectl", args...) // #nosec G204 -- E2E diagnostics command with fixed binary and controlled args.
	output, err := utils.Run(cmd)
	_, _ = fmt.Fprintf(GinkgoWriter, "\n$ kubectl %v\n", args)
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "kubectl command failed: %v\n", err)
	}
	if output == "" {
		_, _ = fmt.Fprintln(GinkgoWriter, "(no output)")
		return
	}
	_, _ = fmt.Fprintln(GinkgoWriter, output)
}

func dumpRollingUpgradeDiagnostics(ctx context.Context, admin client.Client, namespace, clusterName string) {
	if namespace == "" || clusterName == "" {
		return
	}

	_, _ = fmt.Fprintf(GinkgoWriter, "\n========== Rolling Upgrade Diagnostics (%s/%s) ==========\n", namespace, clusterName)
	dumpKubectlOutput("get", "openbaocluster", clusterName, "-n", namespace, "-o", "yaml")
	dumpKubectlOutput("get", "statefulset", clusterName, "-n", namespace, "-o", "yaml")
	dumpKubectlOutput("get", "pods", "-n", namespace, "-o", "wide")
	dumpKubectlOutput("get", "jobs", "-n", namespace, "-o", "wide")
	dumpKubectlOutput("get", "events", "-n", namespace, "--sort-by=.lastTimestamp")

	dumpKubectlOutput("logs", "deployment/openbao-operator-controller", "-n", operatorNamespace, "--tail=400")

	if admin == nil || ctx == nil {
		_, _ = fmt.Fprintln(GinkgoWriter, "Skipping step-down job diagnostics: client/context unavailable")
		return
	}

	jobList := &batchv1.JobList{}
	if err := admin.List(ctx, jobList,
		client.InNamespace(namespace),
		client.MatchingLabels{
			constants.LabelOpenBaoCluster:   clusterName,
			constants.LabelOpenBaoComponent: upgrade.ComponentUpgrade,
		},
	); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "Failed to list upgrade jobs for diagnostics: %v\n", err)
		return
	}

	for i := range jobList.Items {
		job := &jobList.Items[i]
		if job.Annotations == nil {
			continue
		}
		if job.Annotations[upgradeActionAnnotationKey] != upgrade.ExecutorActionRollingStepDownLeader {
			continue
		}

		_, _ = fmt.Fprintf(GinkgoWriter, "\n------ Step-down job diagnostics: %s ------\n", job.Name)
		dumpKubectlOutput("describe", "job", job.Name, "-n", namespace)
		dumpKubectlOutput("get", "pods", "-n", namespace, "-l", fmt.Sprintf("job-name=%s", job.Name), "-o", "wide")
		dumpKubectlOutput("logs", fmt.Sprintf("job/%s", job.Name), "-n", namespace, "--all-containers=true")
	}
}

func newStaleRollingStepDownJob(cluster *openbaov1alpha1.OpenBaoCluster, podName, image string) *batchv1.Job {
	var backoffLimit int32
	runID := upgrade.RollingStepDownRunID(cluster, podName)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      upgrade.ExecutorJobName(cluster, runID),
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				constants.AnnotationOpenBaoOwnerUID: string(cluster.UID),
				upgradeActionAnnotationKey:          upgrade.ExecutorActionRollingStepDownLeader,
				upgradeRunIDAnnotationKey:           runID,
			},
			Labels: map[string]string{
				constants.LabelOpenBaoCluster:        cluster.Name,
				constants.LabelOpenBaoComponent:      upgrade.ComponentUpgrade,
				"e2e.openbao.org/stale-stepdown-job": "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         openbaov1alpha1.GroupVersion.String(),
					Kind:               "OpenBaoCluster",
					Name:               cluster.Name,
					UID:                cluster.UID,
					Controller:         ptrTo(true),
					BlockOwnerDeletion: ptrTo(true),
				},
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptrTo(true),
						RunAsUser:    ptrTo(int64(100)),
						RunAsGroup:   ptrTo(int64(1000)),
						FSGroup:      ptrTo(int64(1000)),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Containers: []corev1.Container{
						{
							Name:    "stale-stepdown",
							Image:   image,
							Command: []string{"/bin/sh", "-ec"},
							Args:    []string{"echo stale-stepdown-job"},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: ptrTo(false),
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
								RunAsNonRoot: ptrTo(true),
							},
						},
					},
				},
			},
		},
	}
}

func createRollingStepDownFixtureJob(ctx context.Context, admin client.Client, job *batchv1.Job) error {
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		return err
	}
	controllerUser := fmt.Sprintf("system:serviceaccount:%s:openbao-operator-controller", operatorNamespace)
	controllerGroups := []string{
		"system:serviceaccounts", "system:serviceaccounts:" + operatorNamespace, "system:authenticated",
	}
	return e2ehelpers.RunWithImpersonation(ctx, cfg, admin.Scheme(), controllerUser, controllerGroups,
		func(controllerClient client.Client) error { return controllerClient.Create(ctx, job) })
}

// === Tests ===

var _ = Describe("Upgrade Strategies", Label("upgrade", "upgrades", "cluster", "slow"), func() {
	ctx := context.Background()

	// --- Rolling Upgrade ---
	Context("Rolling Upgrade", Label("rolling"), Ordered, func() {
		var (
			tenantNamespace string
			tenantFW        *framework.Framework
			upgradeCluster  *openbaov1alpha1.OpenBaoCluster
			initialVersion  string
			initialImage    string
			targetVersion   string
			targetImage     string
			admin           client.Client
		)

		BeforeAll(func() {
			var err error
			tenantFW, err = framework.NewSetup(ctx, "tenant-upgrade", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			// Let the spec release its voter hold before tenant cleanup, even on failure.
			DeferCleanup(cleanupUpgradeFixture, ctx, tenantFW)
			tenantNamespace = tenantFW.Namespace
			admin = tenantFW.Client

			initialVersion = envOrDefault("E2E_UPGRADE_FROM_VERSION", defaultUpgradeFromVersion)
			targetVersion = envOrDefault("E2E_UPGRADE_TO_VERSION", defaultUpgradeToVersion)
			initialImage = fmt.Sprintf("openbao/openbao:%s", initialVersion)
			targetImage = fmt.Sprintf("openbao/openbao:%s", targetVersion)

			if initialVersion == targetVersion {
				Skip(fmt.Sprintf("Upgrade test skipped: versions identical (%s)", initialVersion))
			}

			upgradeCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "upgrade-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           initialVersion,
					Image:             initialImage,
					Replicas:          3,
					ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
						Replicas: 1,
						Service: &openbaov1alpha1.ReadReplicaServiceConfig{
							Enabled: true,
						},
					},
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
							Enabled: true,
						}, // Operator will auto-create upgrade role
						Requests: e2ehelpers.CreateE2ERequests(tenantNamespace),
					},
					TLS: openbaov1alpha1.TLSConfig{
						Enabled:        true,
						Mode:           openbaov1alpha1.TLSModeOperatorManaged,
						RotationPeriod: "720h",
					},
					Storage: openbaov1alpha1.StorageConfig{
						Size: "1Gi",
					},
					Network: &openbaov1alpha1.NetworkConfig{
						APIServerCIDR:        apiServerCIDR,
						APIServerEndpointIPs: apiServerEndpointIPs,
						APIServerEgress:      framework.APIServerEgressForNetworkProfile(),
					},
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Image: upgradeExecutorImage,
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
			Expect(admin.Create(ctx, upgradeCluster)).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.CurrentVersion).To(Equal(initialVersion))

				available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
				g.Expect(available).NotTo(BeNil())
				g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			_, err = tenantFW.WaitForStatefulSetReady(
				ctx,
				upgradeCluster.Name,
				3,
				framework.DefaultLongWaitTimeout,
				framework.DefaultPollInterval,
			)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.ReadReplicas).NotTo(BeNil())
				g.Expect(updated.Status.ReadReplicas.DesiredReplicas).To(Equal(int32(1)))
				g.Expect(updated.Status.ReadReplicas.ReadyReplicas).To(HaveValue(Equal(int32(1))))
				g.Expect(updated.Status.ReadReplicas.RegisteredReplicas).To(HaveValue(Equal(int32(1))))

				for _, condType := range []openbaov1alpha1.ConditionType{
					openbaov1alpha1.ConditionReadReplicasReady,
					openbaov1alpha1.ConditionReadServingAvailable,
					openbaov1alpha1.ConditionRaftMembershipReady,
					openbaov1alpha1.ConditionReadReplicaStorageConfigured,
				} {
					cond := meta.FindStatusCondition(updated.Status.Conditions, string(condType))
					g.Expect(cond).NotTo(BeNil(), "expected read-replica condition %s", condType)
					g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "expected read-replica condition %s to be true", condType)
				}

				readSts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name:      resourceidentity.ReadReplicaStatefulSetName(upgradeCluster),
					Namespace: tenantNamespace,
				}, readSts)).To(Succeed())
				g.Expect(readSts.Status.ReadyReplicas).To(Equal(int32(1)))

				readSvc := &corev1.Service{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name:      resourceidentity.ReadReplicaServiceName(upgradeCluster),
					Namespace: tenantNamespace,
				}, readSvc)).To(Succeed())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
		})

		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}
			if upgradeCluster == nil {
				return
			}

			By("Collecting rolling upgrade diagnostics")
			dumpRollingUpgradeDiagnostics(ctx, admin, tenantNamespace, upgradeCluster.Name)
		})

		It("performs rolling upgrade", Label(
			"e2e-anchor",
			"case:upgrade-rolling-happy-path",
			"covers:lifecycle-job-owner-proof",
			"read-replicas",
			"read-replicas-rolling",
		), func() {
			cfg, err := ctrlconfig.GetConfig()
			Expect(err).NotTo(HaveOccurred())

			By("Writing a secret before upgrade")
			// Note: bao kv put/get automatically adds /data/ for KV v2, so use path without /data/
			secretPath := "secret/rolling-upgrade-test"
			secretData := map[string]string{"foo": "bar", "version": "v1"}
			bypassLabels := map[string]string{
				constants.LabelOpenBaoCluster:   upgradeCluster.Name,
				constants.LabelOpenBaoComponent: "backup",
			}

			// Enable KV engine (idempotent) - dev mode usually has it enabled at secret/
			// but we'll try to write directly first.
			Eventually(func(g Gomega) {
				baoAddr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, upgradeCluster.Name)
				g.Expect(err).NotTo(HaveOccurred())
				err = e2ehelpers.WriteSecretViaJWT(ctx, cfg, admin, tenantNamespace, initialImage, baoAddr, "default", "e2e-test", secretPath, bypassLabels, secretData)
				g.Expect(err).NotTo(HaveOccurred())
			}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed(), "Failed to write pre-upgrade secret")

			// Keep the first replacement pending even if the probe patch needs
			// to retry. The next voter cannot be released until this one is Ready.
			By("Holding the highest ordinal voter until the probe edit is observed")
			firstKey := client.ObjectKey{
				Namespace: tenantNamespace,
				Name:      fmt.Sprintf("%s-%d", upgradeCluster.Name, upgradeCluster.Spec.Replicas-1),
			}
			first := &corev1.Pod{}
			Expect(admin.Get(ctx, firstKey, first)).To(Succeed())
			const probeHold = "test.openbao.org/probe-edit-hold"
			releasePod := holdFixturePod(ctx, cfg, admin, first, probeHold)

			By("Triggering upgrade")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				original := updated.DeepCopy()
				updated.Spec.Version = targetVersion
				updated.Spec.Image = targetImage
				updated.Spec.Probes = &openbaov1alpha1.ProbeConfig{
					Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 180},
				}
				g.Expect(admin.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			// Trigger reconcile to ensure upgrade manager processes the version change
			Expect(tenantFW.TriggerReconcile(ctx, upgradeCluster.Name)).To(Succeed())

			// Wait for upgrade to be initialized - Status.Upgrade must be set
			// This is the authoritative indicator that the upgrade manager has started the upgrade
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).NotTo(BeNil(), "Status.Upgrade should be set when upgrade is initialized")
				g.Expect(updated.Status.Upgrade.TargetVersion).To(Equal(targetVersion))
				g.Expect(updated.Status.Upgrade.FromVersion).To(Equal(initialVersion))
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Verifying the steady read pool and editing the probe while the first voter replacement is pending")
			key := types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}
			observer, err := client.NewWithWatch(cfg, client.Options{Scheme: admin.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			var accepted *appsv1.StatefulSet
			var edited *openbaov1alpha1.OpenBaoCluster
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(observer.Get(ctx, key, updated)).To(Succeed())
				g.Expect(updated.Status.ReadReplicas).NotTo(BeNil())
				g.Expect(updated.Status.ReadReplicas.ReadyReplicas).To(HaveValue(Equal(int32(1))))
				g.Expect(updated.Status.ReadReplicas.RegisteredReplicas).To(HaveValue(Equal(int32(1))))
				for _, condType := range []openbaov1alpha1.ConditionType{
					openbaov1alpha1.ConditionReadReplicasReady,
					openbaov1alpha1.ConditionReadServingAvailable,
					openbaov1alpha1.ConditionRaftMembershipReady,
				} {
					cond := meta.FindStatusCondition(updated.Status.Conditions, string(condType))
					g.Expect(cond).NotTo(BeNil(), "expected read-replica condition %s", condType)
					g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "expected read-replica condition %s to be true", condType)
				}

				readSts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name:      resourceidentity.ReadReplicaStatefulSetName(upgradeCluster),
					Namespace: tenantNamespace,
				}, readSts)).To(Succeed())
				g.Expect(readSts.Status.ReadyReplicas).To(Equal(int32(1)))

				readPods := &corev1.PodList{}
				g.Expect(admin.List(ctx, readPods,
					client.InNamespace(tenantNamespace),
					client.MatchingLabels{
						constants.LabelOpenBaoCluster:      upgradeCluster.Name,
						constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolReadReplica,
					},
				)).To(Succeed())
				g.Expect(readPods.Items).To(HaveLen(1))
				for _, pod := range readPods.Items {
					e2ehelpers.ExpectOpenBaoPodVersion(g, pod, targetVersion)
					g.Expect(pod.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(180)))
				}

				g.Expect(updated.Status.Upgrade).NotTo(BeNil())
				g.Expect(updated.Status.Upgrade.ExecutionID).NotTo(BeEmpty())
				pending := &corev1.Pod{}
				g.Expect(observer.Get(ctx, firstKey, pending)).To(Succeed())
				g.Expect(pending.UID).To(Equal(first.UID))
				g.Expect(pending.DeletionTimestamp).NotTo(BeNil())
				g.Expect(pending.Finalizers).To(ContainElement(probeHold))
				accepted = &appsv1.StatefulSet{}
				g.Expect(observer.Get(ctx, key, accepted)).To(Succeed())
				g.Expect(metav1.IsControlledBy(pending, accepted)).To(BeTrue())
				g.Expect(accepted.Status.UpdateRevision).NotTo(BeEmpty())
				g.Expect(accepted.Spec.Template.Spec.Containers[0].StartupProbe).NotTo(BeNil())
				g.Expect(accepted.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(180)))
				g.Expect(accepted.Spec.UpdateStrategy.RollingUpdate).NotTo(BeNil())
				g.Expect(accepted.Spec.UpdateStrategy.RollingUpdate.Partition).NotTo(BeNil())
				g.Expect(*accepted.Spec.UpdateStrategy.RollingUpdate.Partition).To(BeNumerically(">", 0))
				before := updated.DeepCopy()
				updated.Spec.Probes.Startup.FailureThreshold = 181
				g.Expect(observer.Patch(ctx, updated, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))).To(Succeed())
				edited = updated
			}, 20*time.Minute, framework.DefaultPollInterval).Should(Succeed())

			// The secret reads can span both the voter release and status cleanup.
			monitorDeadline := time.Now().Add(20 * time.Minute)
			releaseCtx, stopRelease := context.WithDeadline(ctx, monitorDeadline)
			defer stopRelease()
			release, err := watchProbeEditRelease(releaseCtx, observer, accepted, edited)
			Expect(err).NotTo(HaveOccurred())
			Expect(releasePod(ctx)).To(Succeed())
			executionID := edited.Status.Upgrade.ExecutionID

			By("Verifying the voter rollout starts on the target version")
			Eventually(func(g Gomega) {
				voterPods := &corev1.PodList{}
				g.Expect(admin.List(ctx, voterPods,
					client.InNamespace(tenantNamespace),
					client.MatchingLabels{
						constants.LabelOpenBaoCluster:      upgradeCluster.Name,
						constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolVoter,
					},
				)).To(Succeed())
				g.Expect(voterPods.Items).To(HaveLen(int(upgradeCluster.Spec.Replicas)))

				voterRolloutStarted := false
				for _, pod := range voterPods.Items {
					if pod.Labels[portopenbao.LabelVersion] == targetVersion {
						voterRolloutStarted = true
						break
					}
				}
				g.Expect(voterRolloutStarted).To(BeTrue(), "expected voter rollout to start after the steady read pool converged")
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Monitoring rolling invariants during upgrade")
			var (
				lastPartition          = upgradeCluster.Spec.Replicas
				lastCompletedPodCount  = 0
				lastUpgradeStartedAt   int64
				lastResourceVersionInt int64
				consecutiveReadFailure = 0
			)

			for time.Now().Before(monitorDeadline) {
				// Read progress last. Once the upgrade completes, workload
				// reconciliation can immediately publish the deferred probe.
				sts := &appsv1.StatefulSet{}
				Expect(admin.Get(ctx, key, sts)).To(Succeed())
				updated := &openbaov1alpha1.OpenBaoCluster{}
				Expect(admin.Get(ctx, key, updated)).To(Succeed())

				// Cache-backed e2e reads can occasionally surface older snapshots while watches catch up.
				// Ignore non-forward resourceVersions so monotonic checks evaluate ordered observations.
				if currentRV, err := strconv.ParseInt(updated.ResourceVersion, 10, 64); err == nil {
					if currentRV <= lastResourceVersionInt {
						time.Sleep(5 * time.Second)
						continue
					}
					lastResourceVersionInt = currentRV
				}

				if updated.Status.Upgrade == nil {
					Expect(<-release).To(Succeed(), "expected a voter release on the accepted template after the probe edit")
					break
				}

				progress := updated.Status.Upgrade
				Expect(progress.ExecutionID).To(Equal(executionID))
				if progress.StartedAt != nil {
					startedAtUnix := progress.StartedAt.UnixNano()
					if lastUpgradeStartedAt == 0 || startedAtUnix != lastUpgradeStartedAt {
						lastUpgradeStartedAt = startedAtUnix
						lastPartition = updated.Spec.Replicas
						lastCompletedPodCount = 0
					}
				}

				Expect(progress.TargetVersion).To(Equal(targetVersion))
				Expect(progress.FromVersion).To(Equal(initialVersion))
				if progress.Failure != nil {
					Expect(progress.Failure.Reason).To(BeEmpty(), "rolling upgrade entered failed state: %s", progress.Failure.Message)
				}

				Expect(progress.CurrentPartition).To(BeNumerically(">=", 0))
				Expect(progress.CurrentPartition).To(BeNumerically("<=", lastPartition), "partition should move monotonically downward")
				lastPartition = progress.CurrentPartition

				Expect(len(progress.CompletedPods)).To(BeNumerically(">=", lastCompletedPodCount), "completed pod list should not shrink")
				lastCompletedPodCount = len(progress.CompletedPods)

				seenOrdinals := make(map[int32]struct{}, len(progress.CompletedPods))
				for _, ordinal := range progress.CompletedPods {
					Expect(ordinal).To(BeNumerically(">=", 0))
					Expect(ordinal).To(BeNumerically("<", updated.Spec.Replicas))
					_, duplicate := seenOrdinals[ordinal]
					Expect(duplicate).To(BeFalse(), "completed pods should not contain duplicate ordinals")
					seenOrdinals[ordinal] = struct{}{}
				}

				if progress.CompletedAt == nil {
					Expect(sts.UID).To(Equal(accepted.UID))
					Expect(sts.Status.UpdateRevision).To(Equal(accepted.Status.UpdateRevision))
					Expect(sts.Spec.Template).To(Equal(accepted.Spec.Template))
				}
				Expect(sts.Status.ReadyReplicas).To(BeNumerically(">=", updated.Spec.Replicas-1), "rolling upgrade should keep at least quorum available")

				baoAddr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, upgradeCluster.Name)
				if err == nil {
					_, err = e2ehelpers.ReadSecretViaJWT(ctx, cfg, admin, tenantNamespace, initialImage, baoAddr, "default", "e2e-test", secretPath, bypassLabels, "foo")
				}
				if err != nil {
					consecutiveReadFailure++
				} else {
					consecutiveReadFailure = 0
				}
				Expect(consecutiveReadFailure).To(BeNumerically("<=", 2), "data plane was unavailable for too long during rolling upgrade")

				time.Sleep(10 * time.Second)
			}

			Expect(time.Now()).To(BeTemporally("<", monitorDeadline), "timed out waiting for rolling upgrade to complete")

			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: upgradeCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).To(BeNil(), "Status.Upgrade should be cleared when upgrade completes")
				g.Expect(updated.Status.CurrentVersion).To(Equal(targetVersion))
				g.Expect(updated.Status.Phase).To(Equal(openbaov1alpha1.ClusterPhaseRunning))
				g.Expect(updated.Status.ReadReplicas).NotTo(BeNil())
				g.Expect(updated.Status.ReadReplicas.DesiredReplicas).To(Equal(int32(1)))
				g.Expect(updated.Status.ReadReplicas.ReadyReplicas).To(HaveValue(Equal(int32(1))))
				g.Expect(updated.Status.ReadReplicas.RegisteredReplicas).To(HaveValue(Equal(int32(1))))
				for _, condType := range []openbaov1alpha1.ConditionType{
					openbaov1alpha1.ConditionReadReplicasReady,
					openbaov1alpha1.ConditionReadServingAvailable,
					openbaov1alpha1.ConditionRaftMembershipReady,
					openbaov1alpha1.ConditionReadReplicaStorageConfigured,
				} {
					cond := meta.FindStatusCondition(updated.Status.Conditions, string(condType))
					g.Expect(cond).NotTo(BeNil(), "expected read-replica condition %s", condType)
					g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "expected read-replica condition %s to be true", condType)
				}

				// Strict verification: Check that all pods are running the target image
				podList := &corev1.PodList{}
				g.Expect(admin.List(ctx, podList, client.InNamespace(tenantNamespace), client.MatchingLabels(map[string]string{
					constants.LabelOpenBaoCluster:   upgradeCluster.Name,
					constants.LabelOpenBaoComponent: constants.ComponentOpenBaoCluster,
				}))).To(Succeed())
				g.Expect(podList.Items).To(HaveLen(int(updated.Spec.Replicas) + 1))

				for _, pod := range podList.Items {
					e2ehelpers.ExpectOpenBaoPodVersion(g, pod, targetVersion)
					g.Expect(pod.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(181)))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
					g.Expect(isPodReady(&pod)).To(BeTrue())
				}

				readSts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name:      resourceidentity.ReadReplicaStatefulSetName(upgradeCluster),
					Namespace: tenantNamespace,
				}, readSts)).To(Succeed())
				g.Expect(readSts.Status.ReadyReplicas).To(Equal(int32(1)))
			}, 20*time.Minute, 10*time.Second).Should(Succeed())

			By("Verifying rolling step-down jobs are deterministic and successful")
			jobs := &batchv1.JobList{}
			Expect(admin.List(ctx, jobs,
				client.InNamespace(tenantNamespace),
				client.MatchingLabels{
					constants.LabelOpenBaoCluster:   upgradeCluster.Name,
					constants.LabelOpenBaoComponent: upgrade.ComponentUpgrade,
				},
			)).To(Succeed())

			stepDownRunIDs := map[string]struct{}{}
			for i := range jobs.Items {
				job := &jobs.Items[i]
				if job.Annotations == nil {
					continue
				}
				if job.Annotations[upgradeActionAnnotationKey] != upgrade.ExecutorActionRollingStepDownLeader {
					continue
				}
				Expect(journey.CheckJobOwner(job, upgradeCluster)).To(Succeed())

				Expect(job.Status.Failed).To(Equal(int32(0)), "step-down job should not fail: %s", job.Name)
				Expect(job.Status.Active).To(BeZero(), "step-down Job %s still has active Pods", job.Name)
				Expect(job.Status.Terminating).To(Or(BeNil(), HaveValue(BeZero())), "step-down Job %s has terminating Pods", job.Name)
				Expect(job.Status.Conditions).To(ContainElement(And(
					HaveField("Type", batchv1.JobComplete), HaveField("Status", corev1.ConditionTrue),
				)), "step-down Job %s has no completion condition", job.Name)

				runID := job.Annotations[upgradeRunIDAnnotationKey]
				Expect(runID).NotTo(BeEmpty(), "step-down job should carry run ID annotation")
				_, duplicate := stepDownRunIDs[runID]
				Expect(duplicate).To(BeFalse(), "step-down jobs should not duplicate run IDs")
				stepDownRunIDs[runID] = struct{}{}
			}
			Expect(len(stepDownRunIDs)).To(BeNumerically("<=", int(upgradeCluster.Spec.Replicas)))

			By("Verifying secret persists after upgrade")
			Eventually(func(g Gomega) {
				baoAddr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, upgradeCluster.Name)
				g.Expect(err).NotTo(HaveOccurred())
				val, err := e2ehelpers.ReadSecretViaJWT(ctx, cfg, admin, tenantNamespace, targetImage, baoAddr, "default", "e2e-test", secretPath, bypassLabels, "foo")
				g.Expect(err).NotTo(HaveOccurred(), "Failed to read post-upgrade secret")
				g.Expect(val).To(Equal("bar"))
			}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())

			By("Verifying upgrade metrics reflect idle state")
			metricsOutput, metricErr := framework.WaitForControllerMetricSubstrings(
				operatorNamespace,
				3*time.Minute,
				"openbao_upgrade_in_progress{",
				fmt.Sprintf(`namespace="%s"`, tenantNamespace),
				fmt.Sprintf(`name="%s"`, upgradeCluster.Name),
				"} 0",
			)
			Expect(metricErr).NotTo(HaveOccurred(), "Last metrics output:\n%s", metricsOutput)
		})
	})

	Context("Rolling Snapshot Recovery", Label("rolling", "snapshot", "recovery"), Ordered, func() {
		var (
			tenantNamespace string
			tenantFW        *framework.Framework
			recoveryCluster *openbaov1alpha1.OpenBaoCluster
			initialVersion  string
			targetVersion   string
			initialImage    string
			targetImage     string
			admin           client.Client
			cfg             *rest.Config
		)

		BeforeAll(func() {
			var err error
			tenantFW, err = framework.NewSetup(ctx, "tenant-rolling-snapshot", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			tenantNamespace = tenantFW.Namespace
			admin = tenantFW.Client

			cfg, err = ctrlconfig.GetConfig()
			Expect(err).NotTo(HaveOccurred())

			initialVersion = envOrDefault("E2E_UPGRADE_FROM_VERSION", defaultUpgradeFromVersion)
			targetVersion = envOrDefault("E2E_UPGRADE_TO_VERSION", defaultUpgradeToVersion)
			initialImage = fmt.Sprintf("openbao/openbao:%s", initialVersion)
			targetImage = fmt.Sprintf("openbao/openbao:%s", targetVersion)

			if initialVersion == targetVersion {
				Skip(fmt.Sprintf("Rolling snapshot recovery test skipped: versions identical (%s)", initialVersion))
			}

			storage := newUpgradeStorage(ctx, admin, cfg)

			credentialsSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rustfs-secret",
					Namespace: tenantNamespace,
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{
					"accessKeyId":     []byte(rustfsAccessKey),
					"secretAccessKey": []byte(rustfsSecretKey),
				},
			}
			Expect(admin.Create(ctx, credentialsSecret)).To(Succeed())

			brokenBackupPolicyRequest := openbaov1alpha1.SelfInitRequest{
				Name:      "override-backup-policy-broken",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "sys/policies/acl/openbao-operator-backup",
				Policy: &openbaov1alpha1.SelfInitPolicy{
					Policy: `path "sys/health" {
  capabilities = ["read"]
}`,
				},
			}

			adminRequests := e2ehelpers.CreateJWTPolicyRoleRequests(
				tenantNamespace,
				"default",
				e2eAdminPolicyName,
				e2eAdminRoleName,
				`path "*" {
  capabilities = ["create", "read", "update", "delete", "list", "sudo"]
}`,
			)

			recoveryCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rolling-snapshot-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           initialVersion,
					Image:             initialImage,
					Replicas:          3,
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
							Enabled: true,
						},
						Requests: append(append([]openbaov1alpha1.SelfInitRequest{}, adminRequests...), append([]openbaov1alpha1.SelfInitRequest{brokenBackupPolicyRequest}, e2ehelpers.CreateE2ERequests(tenantNamespace)...)...),
					},
					TLS: openbaov1alpha1.TLSConfig{
						Enabled:        true,
						Mode:           openbaov1alpha1.TLSModeOperatorManaged,
						RotationPeriod: "720h",
					},
					Storage: openbaov1alpha1.StorageConfig{
						Size: "1Gi",
					},
					Network: &openbaov1alpha1.NetworkConfig{
						APIServerCIDR:        apiServerCIDR,
						APIServerEndpointIPs: apiServerEndpointIPs,
						APIServerEgress:      framework.APIServerEgressForNetworkProfile(),
					},
					Backup: &openbaov1alpha1.BackupSchedule{
						Schedule: "*/5 * * * *",
						Image:    backupExecutorImage,
						Target: openbaov1alpha1.BackupTarget{
							Provider:     constants.StorageProviderS3,
							Endpoint:     upgradeStorageEndpoint(storage.Name),
							Bucket:       rustfsBucket,
							PathPrefix:   "clusters",
							UsePathStyle: true,
							CredentialsSecretRef: &corev1.LocalObjectReference{
								Name: credentialsSecret.Name,
							},
						},
					},
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Image:              upgradeExecutorImage,
						PreUpgradeSnapshot: true,
						Strategy:           openbaov1alpha1.UpdateStrategyRollingUpdate,
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
			Expect(admin.Create(ctx, recoveryCluster)).To(Succeed())

			snapshotNetworkPolicy := newBackupNetworkPolicy(tenantNamespace, recoveryCluster.Name, storage.Name, 9000, "backup")
			snapshotNetworkPolicy.Name = recoveryCluster.Name + "-snapshot-network-policy"
			Expect(admin.Create(ctx, snapshotNetworkPolicy)).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.CurrentVersion).To(Equal(initialVersion))
				g.Expect(updated.Status.Upgrade).To(BeNil())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			_, err = tenantFW.WaitForStatefulSetReady(
				ctx,
				recoveryCluster.Name,
				3,
				framework.DefaultLongWaitTimeout,
				framework.DefaultPollInterval,
			)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterAll(func() {
			if tenantFW != nil {
				cleanupUpgradeFixture(ctx, tenantFW)
			}
		})

		It("retries a failed rolling pre-upgrade snapshot before starting rollout", Label(
			"case:upgrade-strategies-retries-a-failed-rolling-pre-upgrade-fade7ad8",
		), func() {
			recovery := beginSnapshotRecovery(ctx, admin, cfg, recoveryCluster, targetVersion, targetImage)

			By("Checking that the snapshot Job retries its Pods before the rollout starts")
			recovery.requestSnapshot()

			By("Waiting for a terminal failure without replacing any voter or the Job")
			recovery.awaitSnapshotFailure()

			By("Repairing the backup policy in OpenBao without changing the cluster generation")
			recovery.repairBackupPolicy()

			By("Withdrawing the request and waiting for cleanup of the failed snapshot")
			recovery.withdrawUpgrade()

			By("Resubmitting the upgrade and checking the snapshot for the new generation")
			recovery.resubmitUpgrade()

			By("Verifying the rolling upgrade proceeds only after the snapshot succeeds")
			recovery.awaitSuccessfulRollout()
		})
	})

	Context("Rolling Failure Recovery", Label("rolling", "recovery"), Ordered, func() {
		var (
			tenantNamespace string
			tenantFW        *framework.Framework
			recoveryCluster *openbaov1alpha1.OpenBaoCluster
			initialVersion  string
			targetVersion   string
			initialImage    string
			targetImage     string
			brokenTarget    string
			admin           client.Client
		)

		BeforeAll(func() {
			var err error
			tenantFW, err = framework.NewSetup(ctx, "tenant-rolling-retry", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			tenantNamespace = tenantFW.Namespace
			admin = tenantFW.Client

			initialVersion = envOrDefault("E2E_UPGRADE_FROM_VERSION", defaultUpgradeFromVersion)
			targetVersion = envOrDefault("E2E_UPGRADE_TO_VERSION", defaultUpgradeToVersion)
			initialImage = fmt.Sprintf("openbao/openbao:%s", initialVersion)
			targetImage = fmt.Sprintf("openbao/openbao:%s", targetVersion)
			brokenTarget = "openbao/openbao:retry-image-does-not-exist"

			if initialVersion == targetVersion {
				Skip(fmt.Sprintf("Rolling retry recovery test skipped: versions identical (%s)", initialVersion))
			}

			recoveryCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rolling-retry-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           initialVersion,
					Image:             initialImage,
					Replicas:          3,
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
							Enabled: true,
						},
						Requests: e2ehelpers.CreateE2ERequests(tenantNamespace),
					},
					TLS: openbaov1alpha1.TLSConfig{
						Enabled:        true,
						Mode:           openbaov1alpha1.TLSModeOperatorManaged,
						RotationPeriod: "720h",
					},
					Storage: openbaov1alpha1.StorageConfig{
						Size: "1Gi",
					},
					Network: &openbaov1alpha1.NetworkConfig{
						APIServerCIDR:        apiServerCIDR,
						APIServerEndpointIPs: apiServerEndpointIPs,
						APIServerEgress:      framework.APIServerEgressForNetworkProfile(),
					},
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Image: upgradeExecutorImage,
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
			Expect(admin.Create(ctx, recoveryCluster)).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.CurrentVersion).To(Equal(initialVersion))
				g.Expect(updated.Status.Upgrade).To(BeNil())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			_, err = tenantFW.WaitForStatefulSetReady(
				ctx,
				recoveryCluster.Name,
				3,
				framework.DefaultLongWaitTimeout,
				framework.DefaultPollInterval,
			)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterAll(func() {
			if tenantFW != nil {
				cleanupUpgradeFixture(ctx, tenantFW)
			}
		})

		AfterEach(func() {
			if !CurrentSpecReport().Failed() || recoveryCluster == nil {
				return
			}
			By("Collecting rolling retry diagnostics")
			dumpRollingUpgradeDiagnostics(ctx, admin, tenantNamespace, recoveryCluster.Name)
		})

		It("recovers a failed rolling upgrade after a retry request clears stale state", Label(
			"case:upgrade-strategies-recovers-a-failed-rolling-upgrade-after-5a3c4b87",
			"e2e-anchor",
			"covers:lifecycle-job-owner-proof",
			"covers:rolling-retry-rendered-target",
		), func() {
			var failedPartition int32

			By("Triggering a rolling upgrade with a bad non-semver image tag")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				original := updated.DeepCopy()
				updated.Spec.Version = targetVersion
				updated.Spec.Image = brokenTarget
				g.Expect(admin.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			Expect(tenantFW.TriggerReconcile(ctx, recoveryCluster.Name)).To(Succeed())

			By("Waiting for the rolling upgrade to initialize")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).NotTo(BeNil())
				g.Expect(updated.Status.Upgrade.TargetVersion).To(Equal(targetVersion))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Waiting for the first target to run the broken image before expiring its readiness deadline")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(recoveryCluster), updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).NotTo(BeNil())
				g.Expect(updated.Status.Upgrade.Failure).To(BeNil())
				g.Expect(updated.Status.Upgrade.CompletedPods).To(BeEmpty())
				g.Expect(updated.Status.Upgrade.CurrentPartition).To(Equal(updated.Spec.Replicas))
				pod := &corev1.Pod{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Namespace: tenantNamespace, Name: fmt.Sprintf("%s-%d", recoveryCluster.Name, updated.Spec.Replicas-1),
				}, pod)).To(Succeed())
				g.Expect(pod.DeletionTimestamp).To(BeNil())
				g.Expect(pod.Spec.Containers).NotTo(BeEmpty())
				g.Expect(pod.Spec.Containers[0].Image).To(Equal(brokenTarget))
				g.Expect(pod.Status.ContainerStatuses).NotTo(BeEmpty())
				g.Expect(pod.Status.ContainerStatuses[0].Ready).To(BeFalse())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Forcing the real timeout/retry path without waiting ten minutes")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).NotTo(BeNil())
				if updated.Status.Upgrade.Failure == nil || updated.Status.Upgrade.Failure.Reason != upgrade.ReasonPodNotReady {
					original := updated.DeepCopy()
					updated.Status.Upgrade.StartedAt = ptrTo(metav1.NewTime(time.Now().Add(-(upgrade.DefaultPodReadyTimeout + time.Minute))))
					g.Expect(admin.Status().Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
					g.Expect(tenantFW.TriggerReconcile(ctx, recoveryCluster.Name)).To(Succeed())
				}
				g.Expect(updated.Status.Upgrade.Failure).NotTo(BeNil())
				g.Expect(updated.Status.Upgrade.Failure.Reason).To(Equal(upgrade.ReasonPodNotReady))
				g.Expect(updated.Status.Upgrade.CurrentPartition).To(BeNumerically(">", 0))
				failedPartition = updated.Status.Upgrade.CurrentPartition
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Injecting a stale deterministic step-down job for the retry cleanup path")
			targetPod := fmt.Sprintf("%s-%d", recoveryCluster.Name, failedPartition-1)
			Expect(admin.Get(ctx, client.ObjectKeyFromObject(recoveryCluster), recoveryCluster)).To(Succeed())
			failedExecutionID := recoveryCluster.Status.Upgrade.ExecutionID
			Expect(failedExecutionID).NotTo(BeEmpty())
			staleJob := newStaleRollingStepDownJob(recoveryCluster, targetPod, initialImage)
			Expect(journey.CheckJobOwner(staleJob, recoveryCluster)).To(Succeed())
			Expect(createRollingStepDownFixtureJob(ctx, admin, staleJob)).To(Succeed())
			staleJobUID := staleJob.UID

			By("Restoring the target image and requesting a rolling retry")
			retryToken := time.Now().UTC().Format(time.RFC3339Nano)
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				original := updated.DeepCopy()
				updated.Spec.Image = targetImage
				if updated.Spec.Upgrade == nil {
					updated.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{}
				}
				if updated.Spec.Upgrade.Requests == nil {
					updated.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{}
				}
				updated.Spec.Upgrade.Requests.Retry = retryToken
				g.Expect(admin.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			Expect(tenantFW.TriggerReconcile(ctx, recoveryCluster.Name)).To(Succeed())

			By("Verifying retry preparation clears failed status, records the handled request, and removes the stale step-down job")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.Upgrade).NotTo(BeNil())
				g.Expect(updated.Status.Upgrade.Failure).To(BeNil())
				g.Expect(updated.Status.Upgrade.ExecutionID).NotTo(BeEmpty())
				g.Expect(updated.Status.Upgrade.ExecutionID).NotTo(Equal(failedExecutionID))
				g.Expect(updated.Status.UpgradeRequests).NotTo(BeNil())
				g.Expect(updated.Status.UpgradeRequests.LastHandledRetry).To(Equal(retryToken))
				sts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name: portworkload.StableVoterStatefulSetName(updated), Namespace: tenantNamespace,
				}, sts)).To(Succeed())
				g.Expect(sts.Annotations[constants.AnnotationClusterGeneration]).To(Equal(strconv.FormatInt(updated.Generation, 10)))
				g.Expect(sts.Annotations[constants.AnnotationResolvedMainImage]).To(Equal(targetImage))
				g.Expect(sts.Status.ObservedGeneration).To(BeNumerically(">=", sts.Generation))
				g.Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(targetImage))

				job := &batchv1.Job{}
				err := admin.Get(ctx, types.NamespacedName{Name: staleJob.Name, Namespace: tenantNamespace}, job)
				if err == nil {
					g.Expect(job.UID).NotTo(Equal(staleJobUID), "stale step-down job should be deleted before any replacement job is observed")
					return
				}
				g.Expect(client.IgnoreNotFound(err)).To(Succeed())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Verifying the rolling upgrade resumes and completes successfully")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: recoveryCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.CurrentVersion).To(Equal(targetVersion))
				g.Expect(updated.Status.Upgrade).To(BeNil())
				g.Expect(updated.Status.UpgradeRequests).NotTo(BeNil())
				g.Expect(updated.Status.UpgradeRequests.LastHandledRetry).To(Equal(retryToken))
				g.Expect(updated.Status.Phase).To(Equal(openbaov1alpha1.ClusterPhaseRunning))
			}, 30*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
})
