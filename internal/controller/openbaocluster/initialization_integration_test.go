//go:build integration
// +build integration

package openbaocluster

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// envtest has no StatefulSet controller. Report the settled bootstrap
// voter, then let Lifecycle register the version before the next repair.
func registerBootstrapVoter(ctx context.Context, parent *OpenBaoClusterReconciler, req reconcile.Request) {
	GinkgoHelper()
	var sts appsv1.StatefulSet
	Expect(k8sClient.Get(ctx, req.NamespacedName, &sts)).To(Succeed())
	Expect(sts.Spec.Replicas).To(HaveValue(Equal(int32(1))))
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: "bootstrap", UpdateRevision: "bootstrap",
		Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, CurrentReplicas: 1,
	}
	Expect(k8sClient.Status().Update(ctx, &sts)).To(Succeed())
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sts.Name + "-0", Namespace: sts.Namespace, Labels: sts.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: sts.Spec.Template.Spec.Containers[0].Image}}}}
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

	var cluster openbaov1alpha1.OpenBaoCluster
	Expect(k8sClient.Get(ctx, req.NamespacedName, &cluster)).To(Succeed())
	Expect(cluster.Status.CurrentVersion).To(BeEmpty())
	original := cluster.DeepCopy()
	cluster.Status.Initialized = true
	cluster.Status.SelfInitialized = cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled
	Expect(k8sClient.Status().Patch(ctx, &cluster, client.MergeFrom(original))).To(Succeed())

	result, err := (&lifecycleReconciler{parent: parent}).Reconcile(ctx, req)
	Expect(err).NotTo(HaveOccurred())
	Expect(result.RequeueAfter).To(Equal(constants.RequeueShort))
	Expect(k8sClient.Get(ctx, req.NamespacedName, &cluster)).To(Succeed())
	Expect(cluster.Status.CurrentVersion).To(Equal(cluster.Spec.Version))
}

var _ = Describe("OpenBaoCluster Initialization", func() {
	Context("When reconciling initialization state", func() {
		ctx := context.Background()

		newReconciler := func() *testCompositeReconciler {
			parent := &OpenBaoClusterReconciler{
				Client: k8sClient,
				ControllerRuntime: ControllerRuntime{
					APIReader: k8sClient,
				},
				Applications: newTestOpenBaoClusterApplications(testApplicationsOptions{}),
			}
			return &testCompositeReconciler{parent: parent}
		}

		createMinimalCluster := func(name string) *openbaov1alpha1.OpenBaoCluster {
			ensureTenantNamespaceProvisioned(ctx, "default")
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "default",
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  "2.4.4",
					Image:    "openbao/openbao:2.4.4",
					Replicas: 3,
					Profile:  openbaov1alpha1.ProfileDevelopment,
					TLS: openbaov1alpha1.TLSConfig{
						Enabled:        true,
						RotationPeriod: "720h",
					},
					Storage: openbaov1alpha1.StorageConfig{
						Size: "10Gi",
					},
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Image: "openbao/openbao-init:latest",
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			return cluster
		}

		AfterEach(func() {
			var clusterList openbaov1alpha1.OpenBaoClusterList
			err := k8sClient.List(ctx, &clusterList)
			Expect(err).NotTo(HaveOccurred())
			for i := range clusterList.Items {
				_ = k8sClient.Delete(ctx, &clusterList.Items[i])
			}
		})

		It("creates StatefulSet with 1 replica when cluster is not initialized", func() {
			cluster := createMinimalCluster("test-init-replicas")
			cluster.Status.Initialized = false

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}

			_, err := newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			_, err = newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, sts)
			Expect(err).NotTo(HaveOccurred())
			Expect(sts.Spec.Replicas).NotTo(BeNil())
			Expect(*sts.Spec.Replicas).To(Equal(int32(1)))
		})

		It("scales StatefulSet to desired replicas after initialization", func() {
			cluster := createMinimalCluster("test-init-scale")
			cluster.Status.Initialized = false
			cluster.Spec.Replicas = 3

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}

			reconciler := newReconciler()

			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, sts)
			Expect(err).NotTo(HaveOccurred())
			Expect(*sts.Spec.Replicas).To(Equal(int32(1)))

			registerBootstrapVoter(ctx, reconciler.parent, req)

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, sts)
			Expect(err).NotTo(HaveOccurred())
			Expect(*sts.Spec.Replicas).To(Equal(int32(3)))
		})

		It("skips initialization when cluster is already initialized", func() {
			cluster := createMinimalCluster("test-init-skip")
			original := cluster.DeepCopy()
			cluster.Status.Initialized = true
			Expect(k8sClient.Status().Patch(ctx, cluster, client.MergeFrom(original))).To(Succeed())

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}

			reconciler := newReconciler()

			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &openbaov1alpha1.OpenBaoCluster{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.Initialized).To(BeTrue())
		})

		It("renders an inert self-init ConfigMap after self-initialization completes", func() {
			cluster := createMinimalCluster("test-self-init-inert")
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				Requests: []openbaov1alpha1.SelfInitRequest{
					{
						Name:      "bootstrap_policy",
						Operation: openbaov1alpha1.SelfInitOperationUpdate,
						Path:      "sys/policies/acl/bootstrap",
						Policy: &openbaov1alpha1.SelfInitPolicy{
							Policy: `path "secret/*" { capabilities = ["read"] }`,
						},
					},
				},
			}
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}

			reconciler := newReconciler()
			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{}
			// The first pass establishes the finalizer. Its watch event starts repair.
			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			configMapKey := types.NamespacedName{
				Name:      resourceidentity.ConfigInitMapName(cluster),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, configMapKey, configMap)).To(Succeed())
			Expect(configMap.Data[constants.OpenBaoConfigFileName]).To(ContainSubstring("initialize"))
			Expect(configMap.Data[constants.OpenBaoConfigFileName]).To(ContainSubstring("bootstrap_policy"))

			registerBootstrapVoter(ctx, reconciler.parent, req)

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, configMapKey, configMap)).To(Succeed())
			content := configMap.Data[constants.OpenBaoConfigFileName]
			Expect(content).To(Equal(constants.CompletedSelfInitConfig))
			Expect(content).NotTo(ContainSubstring("initialize"))
			Expect(content).NotTo(ContainSubstring("bootstrap_policy"))
		})
	})
})
