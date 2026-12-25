package workload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestMaintenanceOnlyAnnotatesPodsControlledByTheCurrentStatefulSet(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	set := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 1)
	set.UID = "current-set"
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: set.Name + "-0", Namespace: cluster.Namespace, Labels: resourceidentity.VoterPodSelectorLabels(cluster),
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
		},
	}}
	backup := pod.DeepCopy()
	backup.Name = "backup-job-pod"
	backup.Labels[constants.LabelOpenBaoComponent] = constants.ComponentBackup
	backup.OwnerReferences[0].APIVersion = "batch/v1"
	backup.OwnerReferences[0].Kind = "Job"
	backup.OwnerReferences[0].Name = "backup-job"
	backup.OwnerReferences[0].UID = "backup-uid"
	stale := pod.DeepCopy()
	stale.Name = "previous-set-pod"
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

const (
	maintenancePool     = "owned-workload"
	maintenanceOtherUID = "other-uid"
	maintenanceOther    = "another-cluster"
)

type maintenanceFixture struct {
	t       *testing.T
	cluster *openbaov1alpha1.OpenBaoCluster
	set     *appsv1.StatefulSet
	pod     *corev1.Pod
}

// newMaintenanceFixture returns one owned pool with one Pod and all identity labels.
func newMaintenanceFixture(t *testing.T, name string) *maintenanceFixture {
	t.Helper()
	cluster := workloadOwnershipCluster()
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	set := workloadOwnershipStatefulSet(name, cluster.Namespace, workloadOwnershipRef(cluster), 1)
	set.UID, set.Labels = "set-uid", resourceidentity.Labels(cluster)
	set.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name + "-0", Namespace: cluster.Namespace, UID: "pod-uid", Labels: resourceidentity.Labels(cluster),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	return &maintenanceFixture{t: t, cluster: cluster, set: set, pod: pod}
}

func (f *maintenanceFixture) mark() {
	for _, obj := range []client.Object{f.set, f.pod} {
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
		obj.SetAnnotations(annotations)
	}
}

func (f *maintenanceFixture) manager(funcs interceptor.Funcs, others ...client.Object) *Manager {
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(f.cluster, f.set, f.pod).WithObjects(others...).
		WithInterceptorFuncs(funcs).Build()
	return NewManager(c, testScheme, "")
}

func (f *maintenanceFixture) requireMarked(mgr *Manager, set, pod bool) {
	f.t.Helper()
	for obj, want := range map[client.Object]bool{f.set.DeepCopy(): set, f.pod.DeepCopy(): pod} {
		labels := obj.GetLabels()
		require.NoError(f.t, mgr.client.Get(f.t.Context(), client.ObjectKeyFromObject(obj), obj))
		_, marked := obj.GetAnnotations()[constants.AnnotationMaintenance]
		require.Equal(f.t, want, marked, "%T", obj)
		require.Equal(f.t, labels, obj.GetLabels(), "maintenance must not repair labels")
	}
}

func TestOwnedMaintenanceWithoutIdentityLabels(t *testing.T) {
	const name = maintenancePool
	blueGreen := func(c *openbaov1alpha1.OpenBaoCluster) {
		c.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: openbaov1alpha1.UpdateStrategyBlueGreen}
		c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseSyncing, BlueRevision: "blue", GreenRevision: "green",
		}
	}
	for _, pool := range []struct {
		name   string
		status func(*openbaov1alpha1.OpenBaoCluster)
	}{
		{name: name}, {name: name + "-read"}, {name: name + "-blue", status: blueGreen}, {name: name + "-green", status: blueGreen},
	} {
		for _, label := range []string{
			constants.LabelAppName, constants.LabelAppInstance, constants.LabelAppManagedBy, constants.LabelOpenBaoCluster, "all",
		} {
			for _, missing := range []string{"set", "pod", "both"} {
				t.Run(pool.name+"/"+label+"/"+missing, func(t *testing.T) {
					f := newMaintenanceFixture(t, pool.name)
					if pool.status != nil {
						pool.status(f.cluster)
					}
					lose := func(obj client.Object) {
						if label == "all" {
							obj.SetLabels(nil)
							return
						}
						delete(obj.GetLabels(), label)
					}
					if missing != "pod" {
						lose(f.set)
					}
					if missing != "set" {
						lose(f.pod)
					}
					mgr := f.manager(interceptor.Funcs{})
					require.NoError(t, mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster))
					f.requireMarked(mgr, true, true)
					f.cluster.Spec.Maintenance.Enabled = false
					require.NoError(t, mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster))
					f.requireMarked(mgr, false, false)
				})
			}
		}
	}
}

// Each case also lacks a discovery label, so only the direct read can find it.
func TestOwnedMaintenanceRequiresProofForUnlabelledObjects(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*maintenanceFixture)
		// What enabling grants, and what disabling leaves of an earlier grant.
		grantSet, grantPod bool
		keepSet, keepPod   bool
	}{
		{name: "owner annotation missing", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { delete(f.set.Annotations, constants.AnnotationOpenBaoOwnerUID) }},
		{name: "owner annotation of another cluster", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) {
				f.set.Annotations[constants.AnnotationOpenBaoOwnerUID] = maintenanceOtherUID
			}},
		{name: "controller missing", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.set.OwnerReferences = nil }},
		{name: "controller UID of a replaced cluster", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.set.OwnerReferences[0].UID = maintenanceOtherUID }},
		{name: "controller of another kind", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.set.OwnerReferences[0].Kind = maintenanceOther }},
		{name: "owner is not the controller", keepSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.set.OwnerReferences[0].Controller = nil }},
		// An exact owner may still remove its own grant from an object with another label value.
		{name: "StatefulSet labelled for another cluster",
			change: func(f *maintenanceFixture) { f.set.Labels[constants.LabelAppInstance] = maintenanceOther }},
		{name: "Pod labelled for another cluster", grantSet: true,
			change: func(f *maintenanceFixture) { f.pod.Labels[constants.LabelAppInstance] = maintenanceOther }},
		{name: "Pod of a replaced StatefulSet", grantSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.pod.OwnerReferences[0].UID = maintenanceOtherUID }},
		{name: "Pod without a controller", grantSet: true, keepPod: true,
			change: func(f *maintenanceFixture) { f.pod.OwnerReferences = nil }},
		{name: "Pod of a Job", grantSet: true, keepPod: true,
			change: func(f *maintenanceFixture) {
				job := &metav1.ObjectMeta{Name: f.set.Name, UID: f.set.UID}
				f.pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, enabled := range []bool{true, false} {
				f := newMaintenanceFixture(t, maintenancePool)
				delete(f.set.Labels, constants.LabelOpenBaoCluster)
				delete(f.pod.Labels, constants.LabelOpenBaoCluster)
				tt.change(f)
				f.cluster.Spec.Maintenance.Enabled = enabled
				if !enabled {
					f.mark()
				}
				mgr := f.manager(interceptor.Funcs{})
				require.NoError(t, mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster))
				if enabled {
					f.requireMarked(mgr, tt.grantSet, tt.grantPod)
				} else {
					f.requireMarked(mgr, tt.keepSet, tt.keepPod)
				}
			}
		})
	}
}

// During a scale down a Pod above the requested size still belongs to the pool.
func TestOwnedMaintenanceReachesDepartingUnlabelledPod(t *testing.T) {
	f := newMaintenanceFixture(t, maintenancePool)
	f.mark()
	f.set.Spec.Replicas, f.set.Status.Replicas = ptr.To[int32](1), 2
	f.set.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 3}
	f.pod.Name, f.pod.Labels = maintenancePool+"-4", nil
	f.cluster.Spec.Maintenance.Enabled = false
	mgr := f.manager(interceptor.Funcs{})
	require.NoError(t, mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster))
	f.requireMarked(mgr, false, false)
}

// The StatefulSet can change after it is read. Its old identity then grants nothing.
func TestOwnedMaintenanceRefusesChangedStatefulSet(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		f := newMaintenanceFixture(t, maintenancePool)
		f.set.Labels, f.pod.Labels = nil, nil
		f.cluster.Spec.Maintenance.Enabled = enabled
		if !enabled {
			f.mark()
		}
		changed := false
		mgr := f.manager(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, set := obj.(*appsv1.StatefulSet); set && !changed {
					changed = true
					live := f.set.DeepCopy()
					if err := c.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil {
						return err
					}
					live.OwnerReferences[0].UID = maintenanceOtherUID
					if err := c.Update(ctx, live); err != nil {
						return err
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		require.True(t, apierrors.IsConflict(mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster)))
		// The Pod is still controlled by the StatefulSet that was verified, so removing its grant is safe.
		f.requireMarked(mgr, !enabled, false)
	}
}

func TestOwnedMaintenanceRevokesOtherPoolsAfterFailedRead(t *testing.T) {
	f := newMaintenanceFixture(t, maintenancePool)
	f.mark()
	delete(f.set.Labels, constants.LabelOpenBaoCluster)
	f.cluster.Spec.Maintenance.Enabled = false
	failed := errors.New("read failed")
	mgr := f.manager(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == maintenancePool+"-read" {
				return failed
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	require.ErrorIs(t, mgr.ReconcileOwnedMaintenance(t.Context(), f.cluster), failed)
	f.requireMarked(mgr, false, false)
}

// A normal publication restores the StatefulSet labels but not those of its Pods.
func TestPublicationMaintenanceReachesUnlabelledPod(t *testing.T) {
	for _, proven := range []bool{true, false} {
		f := newMaintenanceFixture(t, maintenancePool)
		f.pod.Labels = nil
		if !proven {
			delete(f.set.Annotations, constants.AnnotationOpenBaoOwnerUID)
		}
		mgr := f.manager(interceptor.Funcs{})
		spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
		require.NoError(t, mgr.reconcileMaintenanceAnnotationsForPods(t.Context(), logr.Discard(), f.cluster, spec, f.set))
		f.requireMarked(mgr, false, proven)
	}
}

// A failed lookup says nothing about the other Pods, so they must still gain or lose their grant.
func TestPodMaintenanceContinuesAfterFailedLookup(t *testing.T) {
	lookupErr, patchErr := errors.New("lookup failed"), errors.New("patch failed")
	for _, tt := range []struct {
		name string
		// The ordinals of the Pods. The label selector finds only the first one.
		lookupFails, patchFails int
		changed                 []int
	}{
		{name: "first lookup", lookupFails: 1, patchFails: -1, changed: []int{0, 2}},
		{name: "last lookup", lookupFails: 2, patchFails: -1, changed: []int{0, 1}},
		{name: "lookup and patch of a fetched Pod", lookupFails: 1, patchFails: 2, changed: []int{0}},
		{name: "lookup and patch of the listed Pod", lookupFails: 1, patchFails: 0},
		{name: "patch only", lookupFails: -1, patchFails: 1, changed: []int{0}},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/enabled=%t", tt.name, enabled), func(t *testing.T) {
				f := newMaintenanceFixture(t, maintenancePool)
				f.cluster.Spec.Maintenance.Enabled = enabled
				if !enabled {
					f.mark()
				}
				f.set.Spec.Replicas = ptr.To[int32](3)
				spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
				f.pod.Labels = resourceidentity.PodSelectorLabelsForPoolWithRevision(f.cluster, spec.Pool, spec.Revision)
				name := func(ordinal int) string { return fmt.Sprintf("%s-%d", maintenancePool, ordinal) }
				others := make([]client.Object, 0, 4)
				for _, ordinal := range []int{1, 2} {
					pod := f.pod.DeepCopy()
					pod.Name, pod.Labels = name(ordinal), nil
					others = append(others, pod)
				}
				// The selector also finds these Pods, but they must not change.
				foreign, terminating := f.pod.DeepCopy(), f.pod.DeepCopy()
				foreign.Name, foreign.OwnerReferences[0].UID = "other-set-pod", maintenanceOtherUID
				terminating.Name, terminating.Finalizers = "terminating", []string{"example.com/hold"}
				terminating.DeletionTimestamp = ptr.To(metav1.Now())
				others = append(others, foreign, terminating)

				mgr := f.manager(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key.Name == name(tt.lookupFails) {
							return lookupErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == name(tt.patchFails) {
							return patchErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}, others...)
				err := mgr.reconcileMaintenanceAnnotationsForPods(t.Context(), logr.Discard(), f.cluster, spec, f.set)
				require.Equal(t, tt.lookupFails >= 0, errors.Is(err, lookupErr), "%v", err)
				require.Equal(t, tt.patchFails >= 0, errors.Is(err, patchErr), "%v", err)

				var pods corev1.PodList
				require.NoError(t, mgr.client.List(t.Context(), &pods))
				require.Len(t, pods.Items, 5)
				var changed []int
				for _, pod := range pods.Items {
					if _, marked := pod.Annotations[constants.AnnotationMaintenance]; marked != enabled {
						continue
					}
					ordinal := slices.IndexFunc([]int{0, 1, 2}, func(i int) bool { return pod.Name == name(i) })
					changed = append(changed, ordinal)
				}
				require.Equal(t, tt.changed, changed)
			})
		}
	}
}
