//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

var _ = Describe("Rolling execution identity", Label("upgrade", "upgrades", "rolling", "cluster", "slow", "on-request"), func() {
	It("starts a new execution for each consecutive upgrade", Label(
		"case:rolling-consecutive-execution-identity", "covers:rolling-execution-identity",
	), func() {
		versions, err := twoStepUpgradeVersions()
		Expect(err).NotTo(HaveOccurred())
		AddReportEntry("upgrade-sequence", versions)
		ctx := context.Background()
		f, err := framework.NewSetup(ctx, "tenant-rolling-executions", operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { cleanupUpgradeFixture(ctx, f) })
		cluster := newThreeVoterUpgradeCluster(f.Namespace, "rolling-executions", versions[0])
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				dumpRollingUpgradeDiagnostics(f.Namespace, cluster.Name)
			}
		})
		Eventually(func(g Gomega) {
			g.Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			g.Expect(cluster.Status.Initialized).To(BeTrue())
			g.Expect(cluster.Status.CurrentVersion).To(Equal(versions[0]))
		}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
		_, err = f.WaitForStatefulSetReady(ctx, cluster.Name, 3, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval)
		Expect(err).NotTo(HaveOccurred())

		priorExecution := ""
		for _, target := range versions[1:] {
			By("Requesting rolling target " + target)
			Eventually(func(g Gomega) {
				g.Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
				original := cluster.DeepCopy()
				cluster.Spec.Version = target
				cluster.Spec.Image = fmt.Sprintf("openbao/openbao:%s", target)
				g.Expect(f.Client.Patch(ctx, cluster, client.MergeFrom(original))).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			execution := ""
			Eventually(func(g Gomega) {
				g.Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
				g.Expect(cluster.Status.Upgrade).NotTo(BeNil())
				g.Expect(cluster.Status.Upgrade.ExecutionID).NotTo(BeEmpty())
				execution = cluster.Status.Upgrade.ExecutionID
				g.Expect(execution).NotTo(Equal(priorExecution))
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
				if cluster.Status.Upgrade != nil {
					g.Expect(cluster.Status.Upgrade.ExecutionID).To(Equal(execution))
					g.Expect(cluster.Status.Upgrade.Failure).To(BeNil())
				}
				g.Expect(cluster.Status.CurrentVersion).To(Equal(target))
				g.Expect(cluster.Status.Upgrade).To(BeNil())
			}, 15*time.Minute, framework.DefaultPollInterval).Should(Succeed())
			priorExecution = execution
		}
	})
})
