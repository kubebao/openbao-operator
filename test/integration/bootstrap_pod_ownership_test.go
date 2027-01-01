//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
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
	for _, tt := range []struct {
		name, initialized, sealed string
		wantComplete              bool
	}{
		{name: "ready only"},
		{name: "pending", initialized: "false", sealed: "true"},
		{name: "sealed without live confirmation", initialized: "true", sealed: "true"},
		{name: "malformed registration", initialized: "true", sealed: "unknown"},
		{name: "initialized and unsealed", initialized: "true", sealed: "false", wantComplete: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkBootstrapVoter(t, tt.initialized, tt.sealed, tt.wantComplete)
		})
	}
}

func checkBootstrapVoter(t *testing.T, initialized, sealed string, wantComplete bool) {
	t.Helper()
	namespace := newTestNamespace(t)
	cluster := createMinimalCluster(t, namespace, "bootstrap")
	operator := newControllerClient(t)
	owner := *metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
	annotations := map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
	proof := map[string]string{constants.AnnotationBootstrapCreationID: "bootstrap-fixture"}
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
			Template:    corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: proof}, Spec: spec},
		},
	}
	sts.Annotations[constants.AnnotationBootstrapCreationID] = proof[constants.AnnotationBootstrapCreationID]
	require.NoError(t, operator.Create(ctx, sts))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: sts.Name + "-0", Namespace: namespace, Labels: resourceidentity.VoterPodSelectorLabels(cluster), Annotations: proof,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
			},
		},
		Spec: *spec.DeepCopy(),
	}
	if initialized != "" {
		pod.Labels[portopenbao.LabelInitialized] = initialized
		pod.Labels[portopenbao.LabelSealed] = sealed
	}
	stsController := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	require.NoError(t, stsController.Create(ctx, pod))
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		PodIP:      "192.0.2.1",
		PodIPs:     []corev1.PodIP{{IP: "192.0.2.1"}},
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
	result, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, wantComplete, cluster.Status.Initialized)
	require.Equal(t, wantComplete, cluster.Status.SelfInitialized)
	var observed corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), &observed))
	if !wantComplete {
		require.Equal(t, cm.ResourceVersion, observed.ResourceVersion)
		return
	}
	require.Equal(t, constants.CompletedSelfInitConfig, observed.Data[constants.OpenBaoConfigFileName])

	checkBootstrapAdoptionPermit(t, stsController, pod, sts)
}

func checkBootstrapAdoptionPermit(t *testing.T, controller client.Client, pod *corev1.Pod, sts *appsv1.StatefulSet) {
	t.Helper()
	orphan := pod.DeepCopy()
	orphan.OwnerReferences = nil
	require.NoError(t, controller.Update(ctx, orphan))
	adopt := orphan.DeepCopy()
	adopt.OwnerReferences = pod.OwnerReferences
	// Policy installation can return before the API server enforces the
	// binding. Retry only successful dry runs and check the first rejection.
	var denial error
	require.Eventually(t, func() bool {
		denial = controller.Update(ctx, adopt.DeepCopy(), client.DryRunAll)
		return denial != nil
	}, 5*time.Second, 50*time.Millisecond, "waiting for the voter adoption policy")
	require.ErrorContains(t, denial, "needs a migration permit")

	key := client.ObjectKey{Name: "openbao-operator-openbao-restrict-bootstrap-voter-adoption"}
	setPermits := func(expression string) {
		t.Helper()
		var policy admissionv1.ValidatingAdmissionPolicy
		require.NoError(t, k8sClient.Get(ctx, key, &policy))
		for i := range policy.Spec.Variables {
			if policy.Spec.Variables[i].Name == "bootstrap_adoption_permits" {
				before := policy.DeepCopy()
				policy.Spec.Variables[i].Expression = expression
				require.NoError(t, k8sClient.Patch(ctx, &policy, client.MergeFrom(before)))
				return
			}
		}
		t.Fatal("adoption policy has no permit variable")
	}
	t.Cleanup(func() { setPermits("{}") })
	expression, err := json.Marshal(map[string]string{
		string(pod.UID): pod.Namespace + "/" + pod.Name + "/" + sts.Name + "/" + string(sts.UID),
	})
	require.NoError(t, err)
	setPermits(string(expression))
	require.Eventually(t, func() bool {
		return controller.Update(ctx, adopt.DeepCopy(), client.DryRunAll) == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, controller.Update(ctx, adopt))
	historyChange := adopt.DeepCopy()
	delete(historyChange.Annotations, constants.AnnotationBootstrapCreationID)
	require.ErrorContains(t, controller.Update(ctx, historyChange, client.DryRunAll), "cannot be changed")
}

type bootstrapPodRaftRuntime struct{}

func (bootstrapPodRaftRuntime) ConfigureAutopilot(
	context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, string,
) error {
	return nil
}

func (bootstrapPodRaftRuntime) ReconcileAutopilotConfig(
	context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, portopenbao.AutopilotConfig,
) error {
	return nil
}
