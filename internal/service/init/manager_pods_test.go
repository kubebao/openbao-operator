package init

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestReconcileSelfInitRequiresVerifiedBootstrapVoter(t *testing.T) {
	tests := []struct {
		name         string
		baseRevision string
		change       func(*openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod)
		wantComplete bool
	}{
		{name: "owned unrevisioned voter", wantComplete: true},
		{name: "owned BlueGreen voter", baseRevision: "blue", wantComplete: true},
		{
			name:         "ready BlueGreen voter reports sealed",
			baseRevision: "blue",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, pod *corev1.Pod) {
				pod.Labels[portopenbao.LabelSealed] = "true"
			},
		},
		{
			name:         "ready BlueGreen voter without registration",
			baseRevision: "blue",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, pod *corev1.Pod) {
				delete(pod.Labels, portopenbao.LabelInitialized)
				delete(pod.Labels, portopenbao.LabelSealed)
			},
		},
		{
			name: "owned voter with skewed API server timestamps",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, pod *corev1.Pod) {
				pod.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
				sts.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			},
			wantComplete: true,
		},
		{
			name: "unrelated Pod named ordinal zero",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, pod *corev1.Pod) {
				pod.OwnerReferences = nil
			},
		},
		{
			name: "Pod owned by a previous StatefulSet",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, _ *corev1.Pod) {
				sts.UID = "replacement-uid"
			},
		},
		{
			name: "StatefulSet missing protected owner annotation",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, _ *corev1.Pod) {
				delete(sts.Annotations, constants.AnnotationOpenBaoOwnerUID)
			},
		},
		{
			name: "StatefulSet controlled by another cluster UID",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, _ *corev1.Pod) {
				sts.OwnerReferences[0].UID = "another-cluster-uid"
			},
		},
		{
			name: "Pod missing protected managed labels",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, pod *corev1.Pod) {
				delete(pod.Labels, constants.LabelOpenBaoCluster)
			},
		},
		{
			name: "read-replica Pod",
			change: func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, pod *corev1.Pod) {
				pod.Labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
			},
		},
		{
			name: "BlueGreen voter revision still unknown",
			change: func(cluster *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			},
		},
		{
			name:         "Pod belongs to a different BlueGreen revision",
			baseRevision: "blue",
			change: func(cluster *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
				cluster.Status.BlueGreen.BlueRevision = "new-blue"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					SelfInit: &openbaov1alpha1.SelfInitConfig{Enabled: true},
				},
			}
			podName := "cluster-0"
			if tt.baseRevision != "" {
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
				cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: tt.baseRevision}
				podName = "cluster-" + tt.baseRevision + "-0"
			}
			pod := registeredBootstrapPod(cluster)
			pod.Name = podName
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			sts := bindBootstrapTestPod(cluster, pod)
			config := pendingBootstrapConfig(cluster)
			if tt.change != nil {
				tt.change(cluster, sts, pod)
			}
			clientset := kubernetesfake.NewClientset(sts, pod, config)
			manager := newTestManager(t, &rest.Config{}, clientset, nil)
			_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, tt.wantComplete, cluster.Status.Initialized)
			require.Equal(t, tt.wantComplete, cluster.Status.SelfInitialized)
			got, err := clientset.CoreV1().ConfigMaps(cluster.Namespace).Get(ctx, config.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantComplete {
				require.Equal(t, constants.CompletedSelfInitConfig, got.Data[constants.OpenBaoConfigFileName])
			} else {
				require.Equal(t, config.Data, got.Data, "waiting for a verified Pod must preserve active bootstrap config")
			}
		})
	}
}

func pendingBootstrapConfig(cluster *openbaov1alpha1.OpenBaoCluster) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        resourceidentity.ConfigInitMapName(cluster),
			Namespace:   cluster.Namespace,
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")),
			},
		},
		Data: map[string]string{constants.OpenBaoConfigFileName: "# active bootstrap configuration"},
	}
}

func TestRecoverSelfInitRequiresPublishedInputsAndVerifiedVoter(t *testing.T) {
	for _, tt := range []struct {
		name                                          string
		missing, disabled, foreignVoter, wantComplete bool
		change                                        func(*corev1.ConfigMap)
	}{
		{name: "owned inputs and confirmed voter", wantComplete: true},
		{name: "no published config", missing: true},
		{name: "self-init disabled", disabled: true},
		{name: "previous StatefulSet", foreignVoter: true},
		{name: "empty config", change: func(cm *corev1.ConfigMap) { cm.Data = nil }},
		{name: "unowned config", change: func(cm *corev1.ConfigMap) { cm.OwnerReferences = nil }},
		{name: "previous cluster", change: func(cm *corev1.ConfigMap) {
			cm.Annotations[constants.AnnotationOpenBaoOwnerUID] = "previous-cluster"
		}},
		{name: "deleting config", change: func(cm *corev1.ConfigMap) {
			now := metav1.Now()
			cm.DeletionTimestamp = &now
			cm.Finalizers = []string{"example.com/hold"}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
				Spec:       openbaov1alpha1.OpenBaoClusterSpec{SelfInit: &openbaov1alpha1.SelfInitConfig{Enabled: !tt.disabled}},
			}
			pod := registeredBootstrapPod(cluster)
			sts := bindBootstrapTestPod(cluster, pod)
			if tt.foreignVoter {
				sts.UID = "replacement-statefulset"
			}
			config := pendingBootstrapConfig(cluster)
			if tt.change != nil {
				tt.change(config)
			}
			clientset := kubernetesfake.NewClientset(sts, pod)
			if !tt.missing {
				require.NoError(t, clientset.Tracker().Add(config))
			}
			manager := newTestManager(t, &rest.Config{}, clientset, nil)
			result, err := manager.RecoverSelfInit(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, tt.wantComplete || tt.foreignVoter, result.RequeueAfter > 0)
			require.Equal(t, tt.wantComplete, cluster.Status.Initialized)
			require.Equal(t, tt.wantComplete, cluster.Status.SelfInitialized)
			if !tt.wantComplete {
				for _, action := range clientset.Actions() {
					require.Equal(t, "get", action.GetVerb())
				}
			}
		})
	}
}
