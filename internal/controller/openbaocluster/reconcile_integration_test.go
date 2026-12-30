//go:build integration
// +build integration

package openbaocluster

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

var _ = Describe("OpenBaoCluster Reconcile", func() {
	Context("When reconciling cluster state", func() {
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

		createMinimalCluster := func(name string, paused bool) *openbaov1alpha1.OpenBaoCluster {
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
					Paused:   paused,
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

		// Hold only the initial cluster observation back. Writes and the
		// controller's APIReader still reach the test API server.
		reconcileCachedStatus := func(cached *openbaov1alpha1.OpenBaoCluster, recorder events.EventRecorder) error {
			key := client.ObjectKeyFromObject(cached)
			base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			parent := newReconciler().parent
			parent.Recorder = recorder
			parent.Client = interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if cluster, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && k == key {
						cached.DeepCopyInto(cluster)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			if recorder != nil {
				if err := parent.emitSecurityWarningEvents(ctx, logr.Discard(), cached.DeepCopy()); err != nil {
					return err
				}
			}
			status := &healthReconciler{parent: parent}
			_, err = status.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			return err
		}

		It("preserves a concurrent finalizer when Lifecycle adds its own", func() {
			cached := createMinimalCluster("status-finalizer-conflict", false)
			live := cached.DeepCopy()
			const other = "example.com/another-controller"
			live.Finalizers = []string{other}
			Expect(k8sClient.Update(ctx, live)).To(Succeed())

			lifecycle := &lifecycleReconciler{parent: newReconciler().parent}
			Expect(apierrors.IsConflict(lifecycle.setFinalizer(ctx, cached.DeepCopy(), true))).To(BeTrue())
			current := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), current)).To(Succeed())
			Expect(current.ResourceVersion).To(Equal(live.ResourceVersion))
			Expect(lifecycle.setFinalizer(ctx, current, true)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), current)).To(Succeed())
			Expect(current.Finalizers).To(ConsistOf(other, openbaov1alpha1.OpenBaoClusterFinalizer))
		})

		It("keeps a replacement out of the warning timestamp and Status writes", func() {
			cached := createMinimalCluster("status-warning-replacement", false)
			cached.Finalizers = []string{openbaov1alpha1.OpenBaoClusterFinalizer}
			Expect(k8sClient.Update(ctx, cached)).To(Succeed())
			old := cached.DeepCopy()
			old.Finalizers = nil
			Expect(k8sClient.Update(ctx, old)).To(Succeed())
			Expect(k8sClient.Delete(ctx, old)).To(Succeed())
			replacement := createMinimalCluster(cached.Name, true)
			Expect(replacement.UID).NotTo(Equal(cached.UID))

			recorder := events.NewFakeRecorder(20)
			Expect(reconcileCachedStatus(cached, recorder)).To(HaveOccurred())
			Expect(reconcileCachedStatus(cached, nil)).To(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())
			current := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cached), current)).To(Succeed())
			Expect(current.ResourceVersion).To(Equal(replacement.ResourceVersion))
			Expect(current.Annotations).To(Equal(replacement.Annotations))
			Expect(current.Status).To(Equal(replacement.Status))
		})

		It("retries a warning timestamp after a label edit and respects newer timestamps", func() {
			cached := createMinimalCluster("status-warning-conflict", false)
			cached.Finalizers = []string{openbaov1alpha1.OpenBaoClusterFinalizer}
			Expect(k8sClient.Update(ctx, cached)).To(Succeed())
			live := cached.DeepCopy()
			live.Labels = map[string]string{"example.com/change": "preserve"}
			recent := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
			live.Annotations = map[string]string{
				annotationLastStaticUnsealWarning:    recent,
				annotationLastRootTokenWarning:       recent,
				annotationLastUnsafeAdmissionWarning: recent,
			}
			Expect(k8sClient.Update(ctx, live)).To(Succeed())

			recorder := events.NewFakeRecorder(20)
			Expect(reconcileCachedStatus(cached, recorder)).To(Succeed())
			Expect(recorder.Events).To(Receive(ContainSubstring(ReasonDevelopmentProfile)))
			Expect(recorder.Events).NotTo(Receive())
			current := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cached), current)).To(Succeed())
			Expect(current.Labels).To(Equal(live.Labels))
			Expect(current.Annotations).To(HaveKeyWithValue(annotationLastDevelopmentWarning, Not(BeEmpty())))
			Expect(current.Annotations).To(HaveKeyWithValue(annotationLastRootTokenWarning, recent))
			Expect(current.Status.ObservedGeneration).To(Equal(live.Generation))

			// A second pass can still receive the original cached object.
			Expect(reconcileCachedStatus(cached, recorder)).To(Succeed())
			Expect(recorder.Events).NotTo(Receive())
		})

		It("queues due warnings when the warning timestamp exceeds the annotation limit", func() {
			cluster := createMinimalCluster("status-warning-limit", false)
			cluster.Finalizers = []string{openbaov1alpha1.OpenBaoClusterFinalizer}
			const key = "example.com/note"
			cluster.Annotations = map[string]string{key: strings.Repeat("x", validation.TotalAnnotationSizeLimitB-len(key))}
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

			recorder := events.NewFakeRecorder(20)
			Expect(reconcileCachedStatus(cluster, recorder)).To(Succeed())
			Expect(recorder.Events).To(Receive(ContainSubstring(ReasonDevelopmentProfile)))
			current := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), current)).To(Succeed())
			Expect(current.Annotations).To(Equal(cluster.Annotations))
			Expect(current.Status.ObservedGeneration).To(Equal(cluster.Generation))
		})

		It("retries paused Status with a direct read after a label edit", func() {
			cached := createMinimalCluster("status-paused-label", true)
			cached.Finalizers = []string{openbaov1alpha1.OpenBaoClusterFinalizer}
			Expect(k8sClient.Update(ctx, cached)).To(Succeed())
			live := cached.DeepCopy()
			live.Labels = map[string]string{"example.com/change": "preserve"}
			Expect(k8sClient.Update(ctx, live)).To(Succeed())

			Expect(reconcileCachedStatus(cached, nil)).To(Succeed())
			current := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cached), current)).To(Succeed())
			Expect(current.Status.ObservedGeneration).To(Equal(live.Generation))
			Expect(current.Labels).To(Equal(live.Labels))
		})

		It("adds a finalizer to new clusters", func() {
			cluster := createMinimalCluster("test-finalizer", false)

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}

			_, err := newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &openbaov1alpha1.OpenBaoCluster{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Finalizers).To(ContainElement(openbaov1alpha1.OpenBaoClusterFinalizer))
		})

		It("reconciles an unpaused cluster and updates status conditions", func() {
			cluster := createMinimalCluster("test-unpaused", false)
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
			}
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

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

			updated := &openbaov1alpha1.OpenBaoCluster{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, updated)
			Expect(err).NotTo(HaveOccurred())

			Expect(updated.Status.Phase).To(Equal(openbaov1alpha1.ClusterPhaseInitializing))

			available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
			Expect(available).NotTo(BeNil())
			// No Pods exist yet. Only a complete inventory can establish zero Ready voters.
			Expect(available.Status).To(Equal(metav1.ConditionUnknown))
			Expect(available.Reason).To(Equal("Unknown"))
			Expect(available.ObservedGeneration).To(Equal(updated.Generation))
			// Self-initialization publishes one voter before the first Pod starts.
			Expect(updated.Status.Voters).NotTo(BeNil())
			Expect(updated.Status.Voters.PublishedReplicas).To(HaveValue(Equal(int32(1))))
			Expect(updated.Status.Voters.ReadyReplicas).To(BeNil())
			Expect(updated.Status.Voters.UpdatedReplicas).To(BeNil())

			degraded := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionDegraded))
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Status).To(Equal(metav1.ConditionFalse))
			Expect(degraded.Reason).To(Equal("Reconciling"))

			upgrading := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionUpgrading))
			Expect(upgrading).NotTo(BeNil())
			Expect(upgrading.Status).To(Equal(metav1.ConditionFalse))

			backingUp := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionBackingUp))
			Expect(backingUp).NotTo(BeNil())
			Expect(backingUp.Status).To(Equal(metav1.ConditionFalse))

			tlsReady := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionTLSReady))
			Expect(tlsReady).NotTo(BeNil())
			Expect(tlsReady.Status).To(Equal(metav1.ConditionTrue))
			Expect(tlsReady.Reason).To(Equal("Ready"))
		})

		It("honors spec.paused and sets paused conditions", func() {
			cluster := createMinimalCluster("test-paused", true)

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

			updated := &openbaov1alpha1.OpenBaoCluster{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, updated)
			Expect(err).NotTo(HaveOccurred())

			Expect(updated.Status.Phase).To(Equal(openbaov1alpha1.ClusterPhaseInitializing))

			available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
			Expect(available).NotTo(BeNil())
			Expect(available.Status).To(Equal(metav1.ConditionUnknown))
			Expect(available.Reason).To(Equal("Paused"))

			degraded := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionDegraded))
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Status).To(Equal(metav1.ConditionUnknown))
			Expect(degraded.Reason).To(Equal("Paused"))

			tlsReady := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionTLSReady))
			Expect(tlsReady).NotTo(BeNil())
			Expect(tlsReady.Status).To(Equal(metav1.ConditionUnknown))
			Expect(tlsReady.Reason).To(Equal("Paused"))
		})

		It("does not create workload resources when cluster is paused", func() {
			cluster := createMinimalCluster("test-paused-no-tls", true)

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

			caSecret := &corev1.Secret{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name + constants.SuffixTLSCA,
				Namespace: cluster.Namespace,
			}, caSecret)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			serverSecret := &corev1.Secret{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name + constants.SuffixTLSServer,
				Namespace: cluster.Namespace,
			}, serverSecret)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			statefulSet := &appsv1.StatefulSet{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, statefulSet)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			headlessService := &corev1.Service{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			}, headlessService)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name + constants.SuffixConfigMap,
				Namespace: cluster.Namespace,
			}, configMap)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("reports image version mismatches without mutating existing StatefulSet pods", func() {
			// Stay within one forwarding protocol generation so this fixture reaches
			// the image/tag check instead of the upgrade compatibility check.
			const (
				clusterName     = "test-image-version-mismatch"
				stableImage     = "openbao/openbao:2.6.4"
				mismatchedImage = "openbao/openbao:2.6.3"
				stableVersion   = "2.6.4"
				targetVersion   = "2.6.5"
			)

			cluster := createMinimalCluster(clusterName, false)
			cluster.Finalizers = append(cluster.Finalizers, openbaov1alpha1.OpenBaoClusterFinalizer)
			cluster.Spec.Version = targetVersion
			cluster.Spec.Image = mismatchedImage
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = stableVersion
			Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())

			labels := map[string]string{
				constants.LabelOpenBaoCluster:      cluster.Name,
				constants.LabelOpenBaoComponent:    constants.ComponentOpenBaoCluster,
				constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolVoter,
			}
			replicas := int32(3)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: cluster.Name,
					Replicas:    &replicas,
					Selector: &metav1.LabelSelector{
						MatchLabels: labels,
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: labels,
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  constants.ContainerBao,
									Image: stableImage,
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sts)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, sts)
			})

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			}
			parent := &OpenBaoClusterReconciler{
				Client: k8sClient,
				ControllerRuntime: ControllerRuntime{
					APIReader: k8sClient,
				},
				Applications: newTestOpenBaoClusterApplications(testApplicationsOptions{}),
			}

			result, err := (&lifecycleReconciler{parent: parent}).Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			// The invalid target blocks changes to the voter template. Lifecycle
			// still polls the installed cluster for unrelated repairs.
			Expect(result.RequeueAfter).To(Equal(constants.RequeueStandard))

			currentSTS := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, currentSTS)).To(Succeed())
			Expect(currentSTS.Spec.Template.Spec.Containers).NotTo(BeEmpty())
			Expect(currentSTS.Spec.Template.Spec.Containers[0].Image).To(Equal(stableImage))

			updated := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.Status.Workload).NotTo(BeNil())
			Expect(updated.Status.Workload.LastError).NotTo(BeNil())
			Expect(updated.Status.Workload.LastError.Reason).To(Equal(ReasonImageVersionMismatch))
			Expect(updated.Status.CurrentVersion).To(Equal(stableVersion))

			statusReconciler := &healthReconciler{parent: parent}
			_, err = statusReconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			_, err = statusReconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			degraded := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionDegraded))
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			Expect(degraded.Reason).To(Equal(ReasonImageVersionMismatch))
			Expect(updated.Status.CurrentVersion).To(Equal(stableVersion))
		})

		It("creates CA and server TLS Secrets for a new cluster", func() {
			cluster := createMinimalCluster("test-tls-secrets", false)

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

			caSecret := &corev1.Secret{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name + constants.SuffixTLSCA,
				Namespace: cluster.Namespace,
			}, caSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(caSecret.Data).To(HaveKey("ca.crt"))
			Expect(caSecret.Data).To(HaveKey("ca.key"))

			serverSecret := &corev1.Secret{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      cluster.Name + constants.SuffixTLSServer,
				Namespace: cluster.Namespace,
			}, serverSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(serverSecret.Data).To(HaveKey("tls.crt"))
			Expect(serverSecret.Data).To(HaveKey("tls.key"))
			Expect(serverSecret.Data).To(HaveKey("ca.crt"))
		})
	})
})
