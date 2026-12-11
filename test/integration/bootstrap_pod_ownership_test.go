//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

func TestBootstrapPodOwnershipRealAPI(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	cluster := createMinimalCluster(t, namespace, "bootstrap")
	operator := newControllerClient(t)
	owner := *metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
	annotations := map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
	labels := resourceidentity.VoterPodSelectorLabels(cluster)
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: testOpenBaoImage244}}}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: namespace, Labels: labels, Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: resourceidentity.HeadlessServiceName(cluster),
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template:    corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
		},
	}
	require.NoError(t, operator.Create(ctx, sts))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: sts.Name + "-0", Namespace: namespace, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
			},
		},
		Spec: *spec.DeepCopy(),
	}
	stsController := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	require.NoError(t, stsController.Create(ctx, pod))
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: constants.ContainerBao, Image: testOpenBaoImage244, Ready: true, Started: ptr.To(true),
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}
	require.NoError(t, k8sClient.Status().Update(ctx, pod))

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ConfigInitMapName(cluster), Namespace: namespace,
			Labels: resourceidentity.Labels(cluster), Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Data: map[string]string{constants.OpenBaoConfigFileName: "# active bootstrap configuration"},
	}
	require.NoError(t, operator.Create(ctx, cm))

	controllerConfig := rest.CopyConfig(cfg)
	controllerConfig.Impersonate = rest.ImpersonationConfig{
		UserName: controllerUsername,
		Groups:   []string{"system:masters"},
	}
	clientset, err := kubernetes.NewForConfig(controllerConfig)
	require.NoError(t, err)
	manager, err := initmanager.NewManager(controllerConfig, clientset, nil, bootstrapPodRaftRuntime{})
	require.NoError(t, err)
	_, err = manager.Reconcile(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.True(t, cluster.Status.Initialized)
	require.True(t, cluster.Status.SelfInitialized)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), cm))
	require.Equal(t, constants.CompletedSelfInitConfig, cm.Data[constants.OpenBaoConfigFileName])

	checkBootstrapPodControllerAdmission(t, stsController, pod)
}

func checkBootstrapPodControllerAdmission(t *testing.T, controller client.Client, pod *corev1.Pod) {
	t.Helper()
	const denied = "An existing Pod cannot acquire OpenBao bootstrap voter identity or a new StatefulSet controller"

	t.Run("keep the current controller", func(t *testing.T) {
		update := pod.DeepCopy()
		update.OwnerReferences[0].BlockOwnerDeletion = ptr.To(false)
		require.NoError(t, controller.Update(ctx, update, client.DryRunAll))
	})
	t.Run("reject a different StatefulSet UID", func(t *testing.T) {
		update := pod.DeepCopy()
		update.OwnerReferences[0].UID = "other-controller-uid"
		require.ErrorContains(t, controller.Update(ctx, update, client.DryRunAll), denied)
	})
	t.Run("allow owner removal but reject adoption", func(t *testing.T) {
		update := pod.DeepCopy()
		update.OwnerReferences = nil
		require.NoError(t, controller.Update(ctx, update))

		update.OwnerReferences = pod.OwnerReferences
		require.ErrorContains(t, controller.Update(ctx, update, client.DryRunAll), denied)
	})
}

type bootstrapPodRaftRuntime struct{}

func (bootstrapPodRaftRuntime) ConfigureAutopilot(
	context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, portopenbao.AutopilotConfigurer,
) error {
	return nil
}

func (bootstrapPodRaftRuntime) ReconcileAutopilotConfig(
	context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster,
) error {
	return nil
}
