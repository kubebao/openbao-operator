//go:build integration
// +build integration

package openbaocluster

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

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

			Eventually(func(g Gomega) {
				latest := &openbaov1alpha1.OpenBaoCluster{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				}, latest)
				g.Expect(err).NotTo(HaveOccurred())

				original := latest.DeepCopy()
				latest.Status.Initialized = true
				err = k8sClient.Status().Patch(ctx, latest, client.MergeFrom(original))
				g.Expect(err).NotTo(HaveOccurred())
			}).Should(Succeed())

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, sts)
			Expect(err).NotTo(HaveOccurred())
			Expect(*sts.Spec.Replicas).To(Equal(int32(3)))
		})

		markInitialized := func(cluster *openbaov1alpha1.OpenBaoCluster) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			original := cluster.DeepCopy()
			cluster.Status.Initialized = true
			Expect(k8sClient.Status().Patch(ctx, cluster, client.MergeFrom(original))).To(Succeed())
		}

		unsealSecretUID := func(cluster *openbaov1alpha1.OpenBaoCluster) (types.UID, error) {
			key := types.NamespacedName{Namespace: cluster.Namespace, Name: resourceidentity.UnsealSecretName(cluster)}
			secret := &metav1.PartialObjectMetadata{}
			secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
			err := k8sClient.Get(ctx, key, secret)
			return secret.UID, err
		}

		It("skips initialization when cluster is already initialized", func() {
			cluster := createMinimalCluster("test-init-skip")
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

			// Let bootstrap create the original key before simulating an initialized cluster.
			_, err := newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			originalUID, err := unsealSecretUID(cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(originalUID).NotTo(BeEmpty())
			markInitialized(cluster)

			reconciler := newReconciler()
			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.Status.Initialized).To(BeTrue())
			currentUID, err := unsealSecretUID(cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(currentUID).To(Equal(originalUID))
		})

		It("blocks workload creation when an initialized cluster has lost its static key", func() {
			cluster := createMinimalCluster("test-init-missing-key")
			markInitialized(cluster)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

			_, err := newReconciler().Reconcile(ctx, req)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected a missing key error, got %v", err)
			Expect(err).To(MatchError(ContainSubstring(resourceidentity.UnsealSecretName(cluster))))
			_, err = unsealSecretUID(cluster)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Get(ctx, req.NamespacedName, &appsv1.StatefulSet{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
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
			configMapKey := types.NamespacedName{
				Name:      resourceidentity.ConfigInitMapName(cluster),
				Namespace: cluster.Namespace,
			}
			Expect(k8sClient.Get(ctx, configMapKey, configMap)).To(Succeed())
			Expect(configMap.Data[constants.OpenBaoConfigFileName]).To(ContainSubstring("initialize"))
			Expect(configMap.Data[constants.OpenBaoConfigFileName]).To(ContainSubstring("bootstrap_policy"))

			latest := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, latest)).To(Succeed())
			original := latest.DeepCopy()
			latest.Status.Initialized = true
			latest.Status.SelfInitialized = true
			Expect(k8sClient.Status().Patch(ctx, latest, client.MergeFrom(original))).To(Succeed())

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
