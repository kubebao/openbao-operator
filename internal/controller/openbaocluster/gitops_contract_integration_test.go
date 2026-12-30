//go:build integration
// +build integration

package openbaocluster

import (
	"context"
	"fmt"
	"maps"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	kubeadapter "github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

var _ = Describe("OpenBaoCluster GitOps contract", func() {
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

	desiredCluster := func(name, namespace string) *openbaov1alpha1.OpenBaoCluster {
		return &openbaov1alpha1.OpenBaoCluster{
			TypeMeta: metav1.TypeMeta{
				APIVersion: openbaov1alpha1.GroupVersion.String(),
				Kind:       "OpenBaoCluster",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   namespace,
				Labels:      map[string]string{},
				Annotations: map[string]string{},
			},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Profile:  openbaov1alpha1.ProfileDevelopment,
				Version:  "2.4.4",
				Image:    "openbao/openbao:2.4.4",
				Replicas: 3,
				InitContainer: &openbaov1alpha1.InitContainerConfig{
					Image: "openbao/openbao-init:latest",
				},
				TLS: openbaov1alpha1.TLSConfig{
					Enabled:        true,
					RotationPeriod: "720h",
				},
				SelfInit: &openbaov1alpha1.SelfInitConfig{
					Enabled: true,
				},
				Storage: openbaov1alpha1.StorageConfig{
					Size: "10Gi",
				},
				DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
			},
		}
	}

	normalizeStringMap := func(in map[string]string) map[string]string {
		if in == nil {
			return map[string]string{}
		}
		out := make(map[string]string, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}

	AfterEach(func() {
		var clusterList openbaov1alpha1.OpenBaoClusterList
		err := k8sClient.List(ctx, &clusterList)
		Expect(err).NotTo(HaveOccurred())
		for i := range clusterList.Items {
			_ = k8sClient.Delete(ctx, &clusterList.Items[i])
		}
	})

	It("does not mutate user-owned spec, labels, or annotations across repeated server-side applies", func() {
		const (
			namespace = "default"
			name      = "gitops-contract"
		)
		ensureTenantNamespaceProvisioned(ctx, namespace)

		key := types.NamespacedName{Namespace: namespace, Name: name}
		req := reconcile.Request{NamespacedName: key}

		for i := 0; i < 3; i++ {
			desired := desiredCluster(name, namespace)
			applyConfig, err := kubeadapter.ToApplyConfiguration(desired, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Apply(ctx, applyConfig, client.FieldOwner("argocd"))).To(Succeed())

			want := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, key, want)).To(Succeed())

			_, err = newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			_, err = newReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			got := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Spec).To(Equal(want.Spec), "operator must not mutate spec")
			Expect(normalizeStringMap(got.Labels)).To(Equal(normalizeStringMap(want.Labels)), "operator must not add labels")
			Expect(normalizeStringMap(got.Annotations)).To(Equal(normalizeStringMap(want.Annotations)), "operator must not add annotations")
			Expect(got.Finalizers).To(ContainElement(openbaov1alpha1.OpenBaoClusterFinalizer))
		}

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name + constants.SuffixTLSCA}, secret)).To(Succeed())
	})

	It("checks availability against the serving voters while a replica change is pending", func() {
		ensureTenantNamespaceProvisioned(ctx, "default")
		cluster := desiredCluster("serving-voters", "default")
		cluster.Spec.Replicas = 5
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		cluster.Status.Initialized = true
		cluster.Status.CurrentVersion = cluster.Spec.Version
		Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		key := client.ObjectKeyFromObject(cluster)
		set, pods := publishTestVoters(ctx, cluster)

		check := func(available, current metav1.ConditionStatus, ready *int32) {
			GinkgoHelper()
			// A new reconciler must recover the answer from the API on each pass.
			health := healthReconciler{parent: newReconciler().parent}
			_, err := health.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			live := &openbaov1alpha1.OpenBaoCluster{}
			Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
			Expect(live.UID).To(Equal(cluster.UID))
			Expect(live.Generation).To(Equal(cluster.Generation))
			Expect(live.Status.ObservedGeneration).To(Equal(live.Generation))
			for kind, want := range map[openbaov1alpha1.ConditionType]metav1.ConditionStatus{
				openbaov1alpha1.ConditionAvailable:            available,
				openbaov1alpha1.ConditionVoterTemplateCurrent: current,
			} {
				got := meta.FindStatusCondition(live.Status.Conditions, string(kind))
				Expect(got).NotTo(BeNil())
				Expect(got.ObservedGeneration).To(Equal(live.Generation))
				Expect(got.Status).To(Equal(want), "%s: %s", kind, got.Message)
			}
			if live.Spec.Paused {
				Expect(live.Status.Voters).To(BeNil())
			} else {
				Expect(live.Status.Voters).NotTo(BeNil())
				Expect(live.Status.Voters.PublishedReplicas).To(Equal(set.Spec.Replicas))
				Expect(live.Status.Voters.ReadyReplicas).To(Equal(ready))
				if current == metav1.ConditionUnknown {
					Expect(live.Status.Voters.UpdatedReplicas).To(BeNil())
				} else {
					Expect(live.Status.Voters.UpdatedReplicas).To(Equal(set.Spec.Replicas))
				}
			}
			Expect(live.Status.ReadyReplicas).To(Equal(ptr.Deref(ready, 0)))
			var published appsv1.StatefulSet
			Expect(k8sClient.Get(ctx, key, &published)).To(Succeed())
			Expect(published.ResourceVersion).To(Equal(set.ResourceVersion))
			cluster = live
		}

		five := ptr.To(int32(5))
		check(metav1.ConditionTrue, metav1.ConditionTrue, five)
		By("republishing the image source on an older StatefulSet without changing the Pod template")
		generation, revision := set.Generation, set.Status.UpdateRevision
		delete(set.Annotations, constants.AnnotationVoterTemplateSource)
		Expect(k8sClient.Update(ctx, set)).To(Succeed())
		check(metav1.ConditionTrue, metav1.ConditionUnknown, five)
		set.Annotations[constants.AnnotationVoterTemplateSource] = cluster.Spec.Image
		Expect(k8sClient.Update(ctx, set)).To(Succeed())
		Expect(set.Generation).To(Equal(generation))
		Expect(set.Status.UpdateRevision).To(Equal(revision))
		check(metav1.ConditionTrue, metav1.ConditionTrue, five)

		By("requesting three voters without changing the five serving voters")
		cluster.Spec.Replicas = 3
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		check(metav1.ConditionTrue, metav1.ConditionUnknown, five)
		rv := cluster.ResourceVersion
		check(metav1.ConditionTrue, metav1.ConditionUnknown, five)
		Expect(cluster.ResourceVersion).To(Equal(rv))

		By("losing two voters before the StatefulSet reports the change")
		for _, pod := range pods[3:] {
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		check(metav1.ConditionUnknown, metav1.ConditionUnknown, nil)
		rv = cluster.ResourceVersion
		check(metav1.ConditionUnknown, metav1.ConditionUnknown, nil)
		Expect(cluster.ResourceVersion).To(Equal(rv))
		set.Status.ReadyReplicas = 3
		Expect(k8sClient.Status().Update(ctx, set)).To(Succeed())
		check(metav1.ConditionFalse, metav1.ConditionUnknown, ptr.To(int32(3)))

		By("observing the new population only after publication and convergence")
		set.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
		set.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(cluster.Generation, 10)
		Expect(k8sClient.Update(ctx, set)).To(Succeed())
		check(metav1.ConditionUnknown, metav1.ConditionUnknown, nil)
		for _, pod := range pods[3:] {
			Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		}
		set.Status.ObservedGeneration = set.Generation
		set.Status.Replicas, set.Status.UpdatedReplicas = 3, 3
		Expect(k8sClient.Status().Update(ctx, set)).To(Succeed())
		check(metav1.ConditionTrue, metav1.ConditionTrue, ptr.To(int32(3)))

		By("requesting five voters again without changing the serving population")
		cluster.Spec.Replicas = 5
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		check(metav1.ConditionTrue, metav1.ConditionUnknown, ptr.To(int32(3)))

		By("distinguishing zero Ready voters from a missing observation")
		for _, pod := range pods[:3] {
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		set.Status.ReadyReplicas = 0
		Expect(k8sClient.Status().Update(ctx, set)).To(Succeed())
		check(metav1.ConditionFalse, metav1.ConditionUnknown, ptr.To(int32(0)))
		cluster.Spec.Paused = true
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		check(metav1.ConditionUnknown, metav1.ConditionUnknown, nil)
		Expect(cluster.Status.OpenBao).To(BeNil())
	})
})

// envtest has no StatefulSet controller. Give each voter a real owner UID
// and update the status subresources separately, as the controllers do.
func publishTestVoters(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, []*corev1.Pod) {
	GinkgoHelper()
	labels := resourceidentity.VoterPodSelectorLabels(cluster)
	n := cluster.Spec.Replicas
	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, Labels: labels,
			Annotations: map[string]string{
				constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
				constants.AnnotationClusterGeneration:    strconv.FormatInt(cluster.Generation, 10),
				constants.AnnotationVoterTemplateSource:  cluster.Spec.Image,
				constants.AnnotationResolvedMainImage:    cluster.Spec.Image,
				constants.AnnotationVoterTemplateVersion: cluster.Spec.Version,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: cluster.Name, Replicas: &n, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, set)).To(Succeed())
	DeferCleanup(func() error { return k8sClient.Delete(ctx, set) })
	set.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: set.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n,
		CurrentRevision: "published", UpdateRevision: "published",
	}
	Expect(k8sClient.Status().Update(ctx, set)).To(Succeed())
	pods := make([]*corev1.Pod, n)
	for i := range pods {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-%d", set.Name, i), Namespace: set.Namespace, Labels: maps.Clone(labels),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			},
			Spec: *set.Spec.Template.Spec.DeepCopy(),
		}
		pod.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.UpdateRevision
		pod.Labels[portopenbao.LabelVersion] = cluster.Spec.Version
		pod.Labels[portopenbao.LabelActive] = strconv.FormatBool(i == 0)
		pod.Labels[portopenbao.LabelSealed] = "false"
		pod.Labels[portopenbao.LabelInitialized] = "true"
		pod.Spec.NodeName = "test-node"
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() error { return client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))) })
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		pods[i] = pod
	}
	return set, pods
}
