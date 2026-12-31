//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

var _ = Describe("Manager Resilience", Label("manager", "cluster"), Serial, Ordered, func() {
	ctx := context.Background()

	var (
		f          *framework.Framework
		c          client.Client
		controller *appsv1.Deployment
	)

	countDataPVCs := func(clusterName string) int {
		pvcs := &corev1.PersistentVolumeClaimList{}
		Expect(c.List(ctx, pvcs, client.InNamespace(f.Namespace))).To(Succeed())

		prefix := fmt.Sprintf("data-%s-", clusterName)
		count := 0
		for i := range pvcs.Items {
			if strings.HasPrefix(pvcs.Items[i].Name, prefix) {
				count++
			}
		}
		return count
	}

	countClusterStatefulSets := func(clusterName string) int {
		stsList := &appsv1.StatefulSetList{}
		Expect(c.List(ctx, stsList,
			client.InNamespace(f.Namespace),
			client.MatchingLabels{
				constants.LabelOpenBaoCluster: clusterName,
			},
		)).To(Succeed())
		return len(stsList.Items)
	}

	BeforeAll(func() {
		var err error
		f, err = framework.NewSetup(ctx, "manager-resilience", operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		c = f.Client

		controller, err = getControllerDeployment(ctx, c, operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(controller.Spec.Replicas).NotTo(BeNil())
		Expect(*controller.Spec.Replicas).To(BeNumerically(">", 0))
		Expect(controller.UID).NotTo(BeEmpty())
	})

	AfterEach(func() {
		if controller != nil && controller.Spec.Replicas != nil {
			_, err := scaleControllerDeployment(ctx, c, controller, *controller.Spec.Replicas)
			Expect(err).NotTo(HaveOccurred())
		}
	})

	AfterAll(func() {
		if f == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_ = f.Cleanup(cleanupCtx)
	})

	It("recovers idempotently when the controller restarts during initial and scale reconciliation", Label(
		"e2e-anchor",
		"case:manager-restart-idempotent-reconcile",
		"covers:controller-restart",
		"covers:idempotent-reconcile",
		"covers:scale-reconcile",
	), func() {
		const clusterName = "manager-resilience-cluster"

		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: f.Namespace,
			},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
				Profile:           openbaov1alpha1.ProfileDevelopment,
				Version:           openBaoVersion,
				Image:             openBaoImage,
				Replicas:          1,
				InitContainer: &openbaov1alpha1.InitContainerConfig{
					Enabled: true,
					Image:   configInitImage,
				},
				SelfInit: &openbaov1alpha1.SelfInitConfig{
					Enabled: true,
					OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
						Enabled: true,
					},
					Requests: framework.DefaultAdminSelfInitRequests(),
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
				DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
			},
		}
		Expect(c.Create(ctx, cluster)).To(Succeed())

		By("restarting the controller while the initial reconcile is still in progress")
		Expect(restartControllerDeployment(ctx, c, operatorNamespace)).To(Succeed())

		By("verifying the cluster still converges to a single ready StatefulSet")
		Eventually(func(g Gomega) {
			updated := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, updated)).To(Succeed())
			available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
			g.Expect(available).NotTo(BeNil())
			g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(updated.Status.CurrentVersion).To(Equal(openBaoVersion))
		}, 10*time.Minute, framework.DefaultPollInterval).Should(Succeed())
		_, err := f.WaitForStatefulSetReady(
			ctx,
			clusterName,
			1,
			framework.DefaultLongWaitTimeout,
			framework.DefaultPollInterval,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(countClusterStatefulSets(clusterName)).To(Equal(1))
		Expect(countDataPVCs(clusterName)).To(Equal(1))

		sts, err := f.GetStatefulSet(ctx, clusterName)
		Expect(err).NotTo(HaveOccurred())
		originalUID := sts.UID

		By("scaling the cluster and restarting the controller during the reconcile")
		Eventually(func(g Gomega) {
			updated := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, updated)).To(Succeed())
			original := updated.DeepCopy()
			updated.Spec.Replicas = 2
			g.Expect(c.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
		}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
		Expect(restartControllerDeployment(ctx, c, operatorNamespace)).To(Succeed())

		By("verifying the scale reconcile finishes without duplicating managed resources")
		_, err = f.WaitForStatefulSetReady(
			ctx,
			clusterName,
			2,
			framework.DefaultLongWaitTimeout,
			framework.DefaultPollInterval,
		)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			current := &appsv1.StatefulSet{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, current)).To(Succeed())
			g.Expect(current.UID).To(
				Equal(originalUID),
				"controller restart should resume the same StatefulSet instead of recreating it",
			)
			g.Expect(current.Status.ReadyReplicas).To(Equal(int32(2)))
			g.Expect(countClusterStatefulSets(clusterName)).To(Equal(1))
			g.Expect(countDataPVCs(clusterName)).To(Equal(2))
		}, 10*time.Minute, framework.DefaultPollInterval).Should(Succeed())

		By("reconfirming the cluster returns to an available steady state")
		Eventually(func(g Gomega) {
			updated := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, updated)).To(Succeed())
			available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
			g.Expect(available).NotTo(BeNil())
			g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
		}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	})

	It("fails over leader election and continues reconciling with a second controller replica", Label(
		"e2e-anchor",
		"case:manager-leader-failover",
		"covers:leader-election",
		"covers:controller-failover",
		"covers:post-failover-reconcile",
	), func() {
		const clusterName = "manager-failover-cluster"

		cluster, err := f.CreateDevelopmentCluster(ctx, framework.DevelopmentClusterConfig{
			Name:                 clusterName,
			Replicas:             1,
			Version:              openBaoVersion,
			Image:                openBaoImage,
			ConfigInitImg:        configInitImage,
			APIServerCIDR:        apiServerCIDR,
			APIServerEndpointIPs: apiServerEndpointIPs,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = c.Delete(ctx, cluster) })

		_, err = f.WaitForStatefulSetReady(ctx, clusterName, 1, 10*time.Minute, framework.DefaultPollInterval)
		Expect(err).NotTo(HaveOccurred())
		f.WaitForCondition(clusterName, openbaov1alpha1.ConditionAvailable, metav1.ConditionTrue)

		By("scaling the controller deployment to two replicas")
		scaled, err := scaleControllerDeployment(ctx, c, controller, 2)
		Expect(err).NotTo(HaveOccurred())

		By("capturing the current controller lease holder")
		captureCtx, cancelCapture := context.WithTimeout(ctx, 2*time.Minute)
		defer cancelCapture()
		before, err := waitForControllerPair(captureCtx, c, operatorNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(before.DeploymentUID).To(Equal(controller.UID))
		Expect(before.Generation).To(Equal(scaled.Generation))

		By("deleting the current leader pod to force failover")
		Expect(deleteControllerLeader(captureCtx, c, operatorNamespace, before)).To(Succeed())

		By("waiting for a different controller pod to acquire leadership")
		failoverCtx, cancelFailover := context.WithTimeout(ctx, 3*time.Minute)
		defer cancelFailover()
		Expect(waitForControllerFailover(failoverCtx, c, operatorNamespace, before)).To(Succeed())

		By("updating the cluster after failover and verifying reconciliation still works")
		Eventually(func(g Gomega) {
			updated := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, updated)).To(Succeed())
			original := updated.DeepCopy()
			updated.Spec.Replicas = 2
			g.Expect(c.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
		}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

		_, err = f.WaitForStatefulSetReady(
			ctx,
			clusterName,
			2,
			framework.DefaultLongWaitTimeout,
			framework.DefaultPollInterval,
		)
		Expect(err).NotTo(HaveOccurred())
		f.WaitForCondition(clusterName, openbaov1alpha1.ConditionAvailable, metav1.ConditionTrue)
		Expect(countClusterStatefulSets(clusterName)).To(Equal(1))
		Expect(countDataPVCs(clusterName)).To(Equal(2))
	})

	It("reconciles an existing cluster after the controller is scaled down and back up", Label(
		"case:manager-outage-adopts-existing-cluster",
		"covers:controller-outage",
		"covers:existing-cluster-adoption",
		"covers:post-outage-reconcile",
	), func() {
		const clusterName = "manager-adoption-cluster"

		cluster, err := f.CreateDevelopmentCluster(ctx, framework.DevelopmentClusterConfig{
			Name:                 clusterName,
			Replicas:             1,
			Version:              openBaoVersion,
			Image:                openBaoImage,
			ConfigInitImg:        configInitImage,
			APIServerCIDR:        apiServerCIDR,
			APIServerEndpointIPs: apiServerEndpointIPs,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = c.Delete(ctx, cluster) })

		sts, err := f.WaitForStatefulSetReady(ctx, clusterName, 1, 10*time.Minute, framework.DefaultPollInterval)
		Expect(err).NotTo(HaveOccurred())
		f.WaitForCondition(clusterName, openbaov1alpha1.ConditionAvailable, metav1.ConditionTrue)
		originalUID := sts.UID

		By("scaling the controller deployment to zero replicas")
		stopped, err := scaleControllerDeployment(ctx, c, controller, 0)
		Expect(err).NotTo(HaveOccurred())

		By("changing cluster desired state while the controller is offline")
		Eventually(func(g Gomega) {
			updated := &openbaov1alpha1.OpenBaoCluster{}
			g.Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, updated)).To(Succeed())
			original := updated.DeepCopy()
			updated.Spec.Replicas = 2
			g.Expect(c.Patch(ctx, updated, client.MergeFrom(original))).To(Succeed())
		}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

		Consistently(func() int32 {
			current := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: f.Namespace}, current)).To(Succeed())
			return current.Status.ReadyReplicas
		}, 20*time.Second, framework.DefaultPollInterval).Should(Equal(int32(1)))

		By("scaling the controller deployment back to one replica")
		_, err = scaleControllerDeployment(ctx, c, stopped, 1)
		Expect(err).NotTo(HaveOccurred())

		By("verifying the existing cluster is adopted and reconciled to the new desired state")
		current, err := f.WaitForStatefulSetReady(ctx, clusterName, 2, 10*time.Minute, framework.DefaultPollInterval)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.UID).To(Equal(originalUID), "controller outage should not recreate the StatefulSet")
		f.WaitForCondition(clusterName, openbaov1alpha1.ConditionAvailable, metav1.ConditionTrue)
	})
})
