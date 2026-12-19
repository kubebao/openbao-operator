package workload

import (
	"context"
	"maps"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRevokeOwnedMaintenanceLegacyPools(t *testing.T) {
	cluster := newMinimalCluster("example", "default")
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: "blue"}
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	for _, tc := range []struct {
		name   string
		set    string
		change func(*appsv1.StatefulSet)
		revoke bool
	}{
		{name: "retained voter", set: "example-blue", revoke: true},
		{name: "draining reader", set: "example-read", revoke: true},
		{name: "previous voter", set: "example"},
		{name: "other revision", set: "example-green"},
		{name: "stamped revision", set: "example-green", revoke: true, change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
		}},
		{name: "conflicting stamp", set: "example-read", change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "old-uid"
		}},
		{name: "empty stamp", set: "example-blue", change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = ""
		}},
		{name: "other controller", set: "example-read", change: func(s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "unrelated-cluster-uid"
		}},
		{name: "unmanaged", set: "example-blue", change: func(s *appsv1.StatefulSet) {
			delete(s.Labels, constants.LabelAppManagedBy)
		}},
		{name: "another cluster", set: "example-read", change: func(s *appsv1.StatefulSet) {
			s.Labels[constants.LabelOpenBaoCluster] = "unrelated-cluster"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name: tc.set, Namespace: cluster.Namespace, UID: "set-uid",
				Labels:          resourceidentity.Labels(cluster),
				Annotations:     map[string]string{constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
			}}
			if tc.change != nil {
				tc.change(set)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: set.Name + "-0", Namespace: cluster.Namespace,
				Labels:          resourceidentity.Labels(cluster),
				Annotations:     map[string]string{constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			}}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(set, pod).Build()
			manager := NewManager(c, testScheme, "")
			require.NoError(t, manager.RevokeOwnedMaintenance(t.Context(), cluster))
			for _, obj := range []client.Object{set, pod} {
				want := maps.Clone(obj.GetAnnotations())
				if tc.revoke {
					delete(want, constants.AnnotationMaintenance)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
				require.True(t, maps.Equal(want, obj.GetAnnotations()), "%s annotations = %v, want %v", obj.GetName(), obj.GetAnnotations(), want)
			}
		})
	}
}

func TestRevokeOwnedMaintenanceChecksOwnershipAndVersion(t *testing.T) {
	ctx := t.Context()
	cluster := newMinimalCluster("example", "default")
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: cluster.Name, Namespace: cluster.Namespace, UID: "voter-set",
		Labels: resourceidentity.Labels(cluster),
		Annotations: map[string]string{
			constants.AnnotationMaintenance:     "true",
			constants.AnnotationOpenBaoOwnerUID: string(cluster.UID),
		},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
	}}
	unverified := set.DeepCopy()
	unverified.Name, unverified.UID = "other", "other-set"
	delete(unverified.Annotations, constants.AnnotationOpenBaoOwnerUID)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "example-0", Namespace: cluster.Namespace, ResourceVersion: "1",
		Labels: resourceidentity.Labels(cluster), Annotations: map[string]string{constants.AnnotationMaintenance: "true"},
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
		},
	}}
	other := pod.DeepCopy()
	other.Name = "example-1"
	other.OwnerReferences[0].UID = "previous-set"
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(set, unverified, pod, other).Build()
	stale := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(set, unverified, pod, other).Build()
	pod.OwnerReferences[0].UID = unverified.UID
	require.NoError(t, c.Update(ctx, pod))

	manager := NewManager(c, testScheme, "").WithReader(stale)
	err := manager.RevokeOwnedMaintenance(ctx, cluster)
	require.True(t, apierrors.IsConflict(err), "stale Pod patch returned %v", err)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(set), set))
	require.NotContains(t, set.Annotations, constants.AnnotationMaintenance)
	require.NoError(t, manager.WithReader(c).RevokeOwnedMaintenance(ctx, cluster))
	for _, obj := range []client.Object{unverified, pod, other} {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		require.Equal(t, "true", obj.GetAnnotations()[constants.AnnotationMaintenance], obj.GetName())
	}
}

func TestMaintenanceOnlyAnnotatesPodsControlledByTheCurrentStatefulSet(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	set := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 1)
	set.UID = "current-set"
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: set.Name + "-0", Namespace: cluster.Namespace, Labels: resourceidentity.VoterPodSelectorLabels(cluster),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	backup := pod.DeepCopy()
	backup.Name = "backup-job-pod"
	backup.Labels[constants.LabelOpenBaoComponent] = constants.ComponentBackup
	backup.OwnerReferences[0].APIVersion = "batch/v1"
	backup.OwnerReferences[0].Kind = "Job"
	backup.OwnerReferences[0].Name = "backup-job"
	backup.OwnerReferences[0].UID = "backup-uid"
	stale := pod.DeepCopy()
	stale.Name = "previous"
	stale.OwnerReferences[0].UID = "previous-set"
	unowned := pod.DeepCopy()
	unowned.Name = "orphan"
	unowned.OwnerReferences = nil

	mgr := workloadOwnershipManager(cluster, set, pod, backup, stale, unowned)
	require.NoError(t, mgr.reconcileMaintenanceAnnotationsForPods(t.Context(), logr.Discard(), cluster, spec, set))
	for _, p := range []*corev1.Pod{pod, backup, stale, unowned} {
		require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(p), p))
		if p == pod {
			require.Equal(t, "true", p.Annotations[constants.AnnotationMaintenance])
		} else {
			require.NotContains(t, p.Annotations, constants.AnnotationMaintenance, p.Name)
		}
	}
}

func TestReconcileMaintenanceAnnotationsForPods(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(openbaov1alpha1.AddToScheme(scheme))

	clusterName := "test-cluster"
	namespace := "default"

	baseCluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Maintenance: &openbaov1alpha1.MaintenanceConfig{
				Enabled: true,
			},
		},
	}

	podLabels := map[string]string{
		constants.LabelAppName:             constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:         clusterName,
		constants.LabelAppManagedBy:        constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:      clusterName,
		constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolVoter,
	}

	tests := []struct {
		name            string
		cluster         *openbaov1alpha1.OpenBaoCluster
		existingPods    []corev1.Pod
		revision        string
		wantAnnotations map[string]map[string]string // podName -> annotations
		wantErr         bool
	}{
		{
			name:    "nil cluster",
			cluster: nil,
			wantErr: false,
		},
		{
			name:    "maintenance enabled - adds annotation",
			cluster: baseCluster,
			existingPods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-0",
						Namespace: namespace,
						Labels:    podLabels,
					},
				},
			},
			wantAnnotations: map[string]map[string]string{
				"pod-0": {constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue},
			},
		},
		{
			name: "maintenance disabled - removes annotation",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: false},
				},
			},
			existingPods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-0",
						Namespace: namespace,
						Labels:    podLabels,
						Annotations: map[string]string{
							constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue,
							"other":                         "value",
						},
					},
				},
			},
			wantAnnotations: map[string]map[string]string{
				"pod-0": {"other": "value"},
			},
		},
		{
			name:    "idempotent - no changes if already set",
			cluster: baseCluster,
			existingPods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-0",
						Namespace: namespace,
						Labels:    podLabels,
						Annotations: map[string]string{
							constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue,
						},
					},
				},
			},
			wantAnnotations: map[string]map[string]string{
				"pod-0": {constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue},
			},
		},
		{
			name:    "skips deleted pods",
			cluster: baseCluster,
			existingPods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "pod-0",
						Namespace:         namespace,
						Labels:            podLabels,
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
						// controller-runtime fake client refuses objects with DeletionTimestamp but no finalizers.
						Finalizers: []string{"test.openbao.org/finalizer"},
					},
				},
			},
			wantAnnotations: map[string]map[string]string{
				"pod-0": nil, // Should not have annotation added
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var initObjs []client.Object
			set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace, UID: "set-uid"}}
			for i := range tt.existingPods {
				tt.existingPods[i].OwnerReferences = []metav1.OwnerReference{
					*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
				}
				initObjs = append(initObjs, &tt.existingPods[i])
			}
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(initObjs...).
				WithReturnManagedFields().
				Build()
			mgr := &Manager{client: c}

			err := mgr.reconcileMaintenanceAnnotationsForPods(context.Background(), logr.Discard(), tt.cluster, StatefulSetSpec{
				Pool:     constants.LabelValueOpenBaoWorkloadPoolVoter,
				Revision: tt.revision,
			}, set)
			if (err != nil) != tt.wantErr {
				t.Errorf("reconcileMaintenanceAnnotationsForPods() error = %v, wantErr %v", err, tt.wantErr)
			}

			for podName, wantAnn := range tt.wantAnnotations {
				var pod corev1.Pod
				err := c.Get(context.Background(), types.NamespacedName{Name: podName, Namespace: namespace}, &pod)
				if err != nil {
					t.Fatalf("failed to get pod %s: %v", podName, err)
				}

				if wantAnn == nil {
					if val, ok := pod.Annotations[constants.AnnotationMaintenance]; ok {
						t.Errorf("pod %s has unexpected annotation %s=%s", podName, constants.AnnotationMaintenance, val)
					}
				} else {
					for k, v := range wantAnn {
						if got := pod.Annotations[k]; got != v {
							t.Errorf("pod %s annotation[%s] = %q, want %q", podName, k, got, v)
						}
					}
					// Verify specific maintenance annotation absence if not wanted in map
					if _, ok := wantAnn[constants.AnnotationMaintenance]; !ok {
						if _, has := pod.Annotations[constants.AnnotationMaintenance]; has {
							t.Errorf("pod %s has unexpected annotation %s", podName, constants.AnnotationMaintenance)
						}
					}
				}
			}
		})
	}
}
