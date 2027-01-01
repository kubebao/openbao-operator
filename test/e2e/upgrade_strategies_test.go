//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	"github.com/kubebao/openbao-operator/test/utils"
)

// === Shared Helpers ===

const (
	e2eAdminPolicyName = "e2e-admin"
	e2eAdminRoleName   = "e2e-admin"
)

func ptrTo[T any](v T) *T {
	return &v
}

func voterPoolPods(ctx context.Context, g Gomega, reader client.Reader, sts *appsv1.StatefulSet) []corev1.Pod {
	GinkgoHelper()
	pods := &corev1.PodList{}
	g.Expect(reader.List(ctx, pods, client.InNamespace(sts.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels))).To(Succeed())
	g.Expect(pods.Items).To(HaveLen(int(*sts.Spec.Replicas)))
	for i := range pods.Items {
		g.Expect(pods.Items[i].UID).NotTo(BeEmpty())
		g.Expect(metav1.IsControlledBy(&pods.Items[i], sts)).To(BeTrue())
	}
	return pods.Items
}

func expectSettledVoters(ctx context.Context, g Gomega, reader client.Reader, sts *appsv1.StatefulSet) {
	GinkgoHelper()
	g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
	g.Expect(sts.Status.ObservedGeneration).To(Equal(sts.Generation))
	g.Expect(sts.Status.UpdateRevision).NotTo(BeEmpty())
	g.Expect(sts.Status.UpdatedReplicas).To(Equal(*sts.Spec.Replicas))
	g.Expect(sts.Status.ReadyReplicas).To(Equal(*sts.Spec.Replicas))
	for _, pod := range voterPoolPods(ctx, g, reader, sts) {
		g.Expect(pod.DeletionTimestamp).To(BeNil())
		g.Expect(pod.Labels[appsv1.StatefulSetRevisionLabel]).To(Equal(sts.Status.UpdateRevision))
		g.Expect(isPodReady(&pod)).To(BeTrue())
	}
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

func dumpRollingUpgradeDiagnostics(namespace, clusterName string) {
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

}

func newThreeVoterUpgradeCluster(namespace, name, version string) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
			Profile:           openbaov1alpha1.ProfileDevelopment,
			Version:           version,
			Image:             fmt.Sprintf("openbao/openbao:%s", version),
			Replicas:          3,
			InitContainer:     &openbaov1alpha1.InitContainerConfig{Enabled: true, Image: configInitImage},
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled:  true,
				OIDC:     &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
				Requests: e2ehelpers.CreateE2ERequests(namespace),
			},
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				Mode:           openbaov1alpha1.TLSModeOperatorManaged,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{Size: "1Gi"},
			Network: &openbaov1alpha1.NetworkConfig{
				APIServerCIDR:        apiServerCIDR,
				APIServerEndpointIPs: slices.Clone(apiServerEndpointIPs),
				APIServerEgress:      framework.APIServerEgressForNetworkProfile(),
			},
			DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
		},
	}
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
			originalVoters  *appsv1.StatefulSet
			initialVersion  string
			initialImage    string
			targetVersion   string
			targetImage     string
			admin           client.Client
		)

		readCluster := func(g Gomega, request *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.OpenBaoCluster {
			GinkgoHelper()
			got := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(request), got)).To(Succeed())
			Expect(checkProbeRequest(request, got)).To(Succeed())
			return got
		}

		expectReaderServing := func(g Gomega, updated *openbaov1alpha1.OpenBaoCluster) {
			GinkgoHelper()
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
		}
		expectReaderConfigured := func(g Gomega, updated *openbaov1alpha1.OpenBaoCluster) {
			GinkgoHelper()
			expectReaderServing(g, updated)
			g.Expect(updated.Status.ReadReplicas.DesiredReplicas).To(Equal(int32(1)))
			storage := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionReadReplicaStorageConfigured))
			g.Expect(storage).NotTo(BeNil(), "expected read-replica storage condition")
			g.Expect(storage.Status).To(Equal(metav1.ConditionTrue), "expected configured read-replica storage")
		}
		expectReaderPoolReady := func(g Gomega) {
			GinkgoHelper()
			readSts := &appsv1.StatefulSet{}
			g.Expect(admin.Get(ctx, types.NamespacedName{
				Name:      resourceidentity.ReadReplicaStatefulSetName(upgradeCluster),
				Namespace: tenantNamespace,
			}, readSts)).To(Succeed())
			g.Expect(readSts.Spec.UpdateStrategy.Type).To(Equal(appsv1.RollingUpdateStatefulSetStrategyType))
			g.Expect(readSts.Status.ReadyReplicas).To(Equal(int32(1)))
		}

		// Reobserve the held Pod and cluster only on a definite conflict.
		submit := func(g Gomega, before, request *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.OpenBaoCluster {
			GinkgoHelper()
			got, err := patchProbeRequest(ctx, admin, before, request)
			if apierrors.IsConflict(err) {
				g.Expect(err).NotTo(HaveOccurred())
			}
			Expect(err).NotTo(HaveOccurred())
			return got
		}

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

			upgradeCluster = newThreeVoterUpgradeCluster(tenantNamespace, "upgrade-cluster", initialVersion)
			upgradeCluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 1,
				Service:  &openbaov1alpha1.ReadReplicaServiceConfig{Enabled: true},
			}
			Expect(admin.Create(ctx, upgradeCluster)).To(Succeed())
			Expect(upgradeCluster.UID).NotTo(BeEmpty())

			Eventually(func(g Gomega) {
				updated := readCluster(g, upgradeCluster)
				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.CurrentVersion).To(Equal(initialVersion))

				available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
				g.Expect(available).NotTo(BeNil())
				g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			originalVoters, err = tenantFW.WaitForStatefulSetReady(
				ctx,
				upgradeCluster.Name,
				3,
				framework.DefaultLongWaitTimeout,
				framework.DefaultPollInterval,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(originalVoters.UID).NotTo(BeEmpty())
			Expect(originalVoters.DeletionTimestamp).To(BeNil())
			Expect(metav1.IsControlledBy(originalVoters, upgradeCluster)).To(BeTrue())
			Eventually(func(g Gomega) {
				updated := readCluster(g, upgradeCluster)
				expectReaderConfigured(g, updated)
				expectReaderPoolReady(g)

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
			dumpRollingUpgradeDiagnostics(tenantNamespace, upgradeCluster.Name)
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

			By("Holding the reader so voter publication can be checked during the reader rollout")
			const probeHold = "test.openbao.org/probe-edit-hold"
			readerKey := client.ObjectKey{Namespace: tenantNamespace, Name: resourceidentity.ReadReplicaStatefulSetName(upgradeCluster) + "-0"}
			reader := &corev1.Pod{}
			Expect(admin.Get(ctx, readerKey, reader)).To(Succeed())
			Expect(reader.DeletionTimestamp).To(BeNil())
			releaseReader := holdFixturePod(ctx, cfg, admin, reader, probeHold)

			// The leader can have any ordinal. Hold all originals so the operator
			// can select a standby and we can observe the first deletion.
			By("Holding the first voter replacement until the probe edit is observed")
			key := client.ObjectKeyFromObject(upgradeCluster)
			Expect(admin.Get(ctx, key, originalVoters)).To(Succeed())
			expectSettledVoters(ctx, Default, admin, originalVoters)
			originals := voterPoolPods(ctx, Default, admin, originalVoters)
			releases := make(map[types.UID]func(context.Context) error, len(originals))
			for i := range originals {
				pod := &originals[i]
				Expect(pod.DeletionTimestamp).To(BeNil())
				releases[pod.UID] = holdFixturePod(ctx, cfg, admin, pod, probeHold)
			}
			pendingVoters := func(g Gomega) int {
				deleting := 0
				for _, pod := range voterPoolPods(ctx, g, admin, originalVoters) {
					Expect(releases).To(HaveKey(pod.UID))
					Expect(pod.Finalizers).To(ContainElement(probeHold))
					if pod.DeletionTimestamp != nil {
						deleting++
					}
				}
				Expect(deleting).To(BeNumerically("<=", 1), "only one voter may be replaced at a time")
				return deleting
			}

			By("Triggering upgrade")
			trigger := time.Now().UTC().Format(time.RFC3339Nano)
			var requested *openbaov1alpha1.OpenBaoCluster
			Eventually(func(g Gomega) {
				before := readCluster(g, upgradeCluster)
				Expect(before.Status.Upgrade).To(BeNil())
				Expect(pendingVoters(g)).To(BeZero())

				request := before.DeepCopy()
				request.Spec.Version, request.Spec.Image = targetVersion, targetImage
				request.Spec.Probes = &openbaov1alpha1.ProbeConfig{
					Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 180},
				}
				if request.Annotations == nil {
					request.Annotations = make(map[string]string)
				}
				request.Annotations[framework.ReconcileTriggerAnnotationKey] = trigger
				requested = submit(g, before, request)
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			// A readback of the first PATCH may already identify this execution.
			Eventually(func(g Gomega) {
				updated := readCluster(g, requested)
				g.Expect(updated.Status.Upgrade).NotTo(BeNil(), "expected the upgrade to start")
				g.Expect(updated.Status.Upgrade.ExecutionID).NotTo(BeEmpty())
				requested = updated
				g.Expect(updated.Status.Upgrade.TargetVersion).To(Equal(targetVersion))
				g.Expect(updated.Status.Upgrade.FromVersion).To(Equal(initialVersion))
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Checking the original voter template while the reader is terminating")
			Eventually(func(g Gomega) {
				held := &corev1.Pod{}
				g.Expect(admin.Get(ctx, readerKey, held)).To(Succeed())
				Expect(held.UID).To(Equal(reader.UID))
				g.Expect(held.DeletionTimestamp).NotTo(BeNil())
				voters := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, key, voters)).To(Succeed())
				Expect(voters.UID).To(Equal(originalVoters.UID))
				Expect(voters.Spec.Template).To(Equal(originalVoters.Spec.Template))
				Expect(pendingVoters(g)).To(BeZero())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			Expect(releaseReader(ctx)).To(Succeed())

			By("Verifying the steady read pool and editing the probe while the first voter replacement is pending")
			observer, err := client.NewWithWatch(cfg, client.Options{Scheme: admin.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			var accepted *appsv1.StatefulSet
			var edited *openbaov1alpha1.OpenBaoCluster
			Eventually(func(g Gomega) {
				updated := readCluster(g, requested)
				Expect(updated.Status.Upgrade).NotTo(BeNil())
				expectReaderServing(g, updated)
				expectReaderPoolReady(g)

				replacement := &corev1.Pod{}
				g.Expect(admin.Get(ctx, readerKey, replacement)).To(Succeed())
				g.Expect(replacement.UID).NotTo(Equal(reader.UID))
				e2ehelpers.ExpectOpenBaoPodVersion(g, *replacement, targetVersion)
				g.Expect(replacement.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(180)))

				g.Expect(pendingVoters(g)).To(Equal(1))
				accepted = &appsv1.StatefulSet{}
				g.Expect(observer.Get(ctx, key, accepted)).To(Succeed())
				Expect(accepted.UID).To(Equal(originalVoters.UID))
				Expect(metav1.IsControlledBy(accepted, upgradeCluster)).To(BeTrue())
				Expect(accepted.DeletionTimestamp).To(BeNil())
				g.Expect(accepted.Status.UpdateRevision).NotTo(BeEmpty())
				g.Expect(accepted.Spec.Template.Spec.Containers[0].StartupProbe).NotTo(BeNil())
				g.Expect(accepted.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(180)))
				g.Expect(accepted.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
				g.Expect(accepted.Status.UpdatedReplicas).To(BeZero())
				request := updated.DeepCopy()
				request.Spec.Probes.Startup.FailureThreshold = 181
				edited = submit(g, updated, request)
			}, 20*time.Minute, framework.DefaultPollInterval).Should(Succeed())

			// The secret reads can span both the voter release and status cleanup.
			monitorDeadline := time.Now().Add(20 * time.Minute)
			releaseCtx, stopRelease := context.WithDeadline(ctx, monitorDeadline)
			defer stopRelease()
			release, err := watchProbeEditRelease(releaseCtx, observer, accepted, edited)
			Expect(err).NotTo(HaveOccurred())
			Expect(pendingVoters(Default)).To(Equal(1))
			for _, releasePod := range releases {
				Expect(releasePod(ctx)).To(Succeed())
			}

			By("Verifying the voter rollout starts on the target version")
			Eventually(func(g Gomega) {
				replacements := 0
				for _, pod := range voterPoolPods(ctx, g, admin, accepted) {
					if pod.Labels[portopenbao.LabelVersion] == targetVersion && pod.Labels[appsv1.StatefulSetRevisionLabel] == accepted.Status.UpdateRevision {
						g.Expect(releases).NotTo(HaveKey(pod.UID))
						g.Expect(pod.Spec.Containers[0].StartupProbe).NotTo(BeNil())
						g.Expect(pod.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(180)))
						replacements++
					}
				}
				g.Expect(replacements).To(BeNumerically(">", 0), "waiting for a replacement voter on the accepted revision")
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			By("Monitoring rolling invariants during upgrade")
			var (
				lastCompletedPodCount  = 0
				lastResourceVersion    string
				consecutiveReadFailure = 0
			)

			for time.Now().Before(monitorDeadline) {
				// Read progress last. Once the upgrade completes, workload
				// reconciliation can immediately publish the deferred probe.
				sts := &appsv1.StatefulSet{}
				Expect(admin.Get(ctx, key, sts)).To(Succeed())
				Expect(sts.UID).To(Equal(accepted.UID))
				Expect(sts.DeletionTimestamp).To(BeNil())
				updated := readCluster(Default, edited)
				if updated.Status.Upgrade == nil {
					Expect(<-release).To(Succeed(), "expected a voter release on the accepted template after the probe edit")
					break
				}

				progress := updated.Status.Upgrade
				if progress.CompletedAt == nil {
					Expect(sts.Status.UpdateRevision).To(Equal(accepted.Status.UpdateRevision))
					Expect(sts.Spec.Template).To(Equal(accepted.Spec.Template))
				}
				Expect(sts.Status.ReadyReplicas).To(BeNumerically(">=", updated.Spec.Replicas-1), "rolling upgrade should keep at least quorum available")

				// A repeated cluster version can accompany a new StatefulSet observation.
				if updated.ResourceVersion == lastResourceVersion {
					time.Sleep(5 * time.Second)
					continue
				}
				lastResourceVersion = updated.ResourceVersion

				Expect(progress.TargetVersion).To(Equal(targetVersion))
				Expect(progress.FromVersion).To(Equal(initialVersion))
				if progress.Failure != nil {
					Expect(progress.Failure.Reason).To(BeEmpty(), "rolling upgrade entered failed state: %s", progress.Failure.Message)
				}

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
				updated := readCluster(g, edited)
				g.Expect(updated.Status.Upgrade).To(BeNil(), "Status.Upgrade should be cleared when upgrade completes")
				g.Expect(updated.Status.CurrentVersion).To(Equal(targetVersion))
				g.Expect(updated.Status.Phase).To(Equal(openbaov1alpha1.ClusterPhaseRunning))
				expectReaderConfigured(g, updated)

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

				expectReaderPoolReady(g)
			}, 20*time.Minute, 10*time.Second).Should(Succeed())

			By("Verifying the controller stepped down the leader")
			// Every voter is replaced, so at least one of them had to hand over.
			metricsOutput, metricErr := framework.WaitForControllerMetricSubstrings(
				operatorNamespace,
				3*time.Minute,
				"openbao_upgrade_stepdown_total{",
				fmt.Sprintf(`namespace="%s"`, tenantNamespace),
				fmt.Sprintf(`name="%s"`, upgradeCluster.Name),
			)
			Expect(metricErr).NotTo(HaveOccurred(), "Last metrics output:\n%s", metricsOutput)

			By("Verifying secret persists after upgrade")
			Eventually(func(g Gomega) {
				baoAddr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, upgradeCluster.Name)
				g.Expect(err).NotTo(HaveOccurred())
				val, err := e2ehelpers.ReadSecretViaJWT(ctx, cfg, admin, tenantNamespace, targetImage, baoAddr, "default", "e2e-test", secretPath, bypassLabels, "foo")
				g.Expect(err).NotTo(HaveOccurred(), "Failed to read post-upgrade secret")
				g.Expect(val).To(Equal("bar"))
			}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())

			By("Verifying upgrade metrics reflect idle state")
			metricsOutput, metricErr = framework.WaitForControllerMetricSubstrings(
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

			recoveryCluster = newThreeVoterUpgradeCluster(tenantNamespace, "rolling-snapshot-cluster", initialVersion)
			recoveryCluster.Spec.SelfInit.Requests = slices.Concat(
				adminRequests,
				[]openbaov1alpha1.SelfInitRequest{brokenBackupPolicyRequest},
				recoveryCluster.Spec.SelfInit.Requests,
			)
			recoveryCluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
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
			}
			recoveryCluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
				Strategy:           openbaov1alpha1.UpdateStrategyRollingUpdate,
				PreUpgradeSnapshot: true,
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
			targetImage = fmt.Sprintf("openbao/openbao:%s", targetVersion)
			brokenTarget = "openbao/openbao:retry-image-does-not-exist"

			if initialVersion == targetVersion {
				Skip(fmt.Sprintf("Rolling retry recovery test skipped: versions identical (%s)", initialVersion))
			}

			recoveryCluster = newThreeVoterUpgradeCluster(tenantNamespace, "rolling-retry-cluster", initialVersion)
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
			dumpRollingUpgradeDiagnostics(tenantNamespace, recoveryCluster.Name)
		})

		It("recovers a failed rolling upgrade after a retry request clears stale state", Label(
			"case:upgrade-strategies-recovers-a-failed-rolling-upgrade-after-5a3c4b87",
			"e2e-anchor",
			"covers:lifecycle-job-owner-proof",
			"covers:rolling-retry-rendered-target",
		), func() {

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
				sts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(updated), sts)).To(Succeed())
				g.Expect(metav1.IsControlledBy(sts, updated)).To(BeTrue())
				g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
				broken := 0
				for _, pod := range voterPoolPods(ctx, g, admin, sts) {
					g.Expect(pod.DeletionTimestamp).To(BeNil())
					if portworkload.OpenBaoContainerImage(&pod.Spec) == brokenTarget {
						broken++
						g.Expect(pod.Status.ContainerStatuses).NotTo(BeEmpty())
						g.Expect(isPodReady(&pod)).To(BeFalse())
					} else {
						g.Expect(isPodReady(&pod)).To(BeTrue())
					}
				}
				g.Expect(broken).To(Equal(1))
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
				g.Expect(updated.Status.Upgrade.CompletedPods).To(BeEmpty())
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			Expect(admin.Get(ctx, client.ObjectKeyFromObject(recoveryCluster), recoveryCluster)).To(Succeed())
			failedExecutionID := recoveryCluster.Status.Upgrade.ExecutionID
			Expect(failedExecutionID).NotTo(BeEmpty())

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

			By("Verifying retry preparation clears failed status and records the handled request")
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
