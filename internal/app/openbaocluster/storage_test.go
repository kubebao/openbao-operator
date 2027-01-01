package openbaocluster

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	openbao "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestStorageReconciler_ExpandsPVCs(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size: "20Gi",
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)
	markStorageTestPVC(cluster, pvc)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)

	got := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(pvc), got))
	require.Equal(t, resource.MustParse("20Gi"), got.Spec.Resources.Requests[corev1.ResourceStorage])
}

func TestStorageReconciler_RejectsShrink(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size: "5Gi",
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)
	markStorageTestPVC(cluster, pvc)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.Error(t, err)
	require.Contains(t, err.Error(), constants.ReasonStorageShrinkNotSupported)
}

func TestStorageReconciler_RejectsStorageClassChangeWhenPVCClassIsUnset(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	className := "gp3"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size:             "10Gi",
				StorageClassName: &className,
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)
	markStorageTestPVC(cluster, pvc)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.Error(t, err)
	require.Contains(t, err.Error(), constants.ReasonStorageClassChangeNotSupported)
}

func TestStorageReconciler_IgnoresACMECachePVCForStorageClassValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	className := "gp3"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size:             "10Gi",
				StorageClassName: &className,
			},
		},
	}

	dataPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &className,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, dataPVC)

	acmeClass := "efs-acme"
	acmeCachePVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-acme-cache",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &acmeClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dataPVC, acmeCachePVC).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)
}

func TestStorageReconciler_ExpandsReadReplicaPVCsUsingReadReplicaStorageSpec(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	readClass := "read-gp3"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
				Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
					Size:             quantityPtr(resource.MustParse("20Gi")),
					StorageClassName: &readClass,
				},
			},
		},
	}

	voterPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, voterPVC)
	readPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-" + resourceidentity.ReadReplicaStatefulSetName(cluster) + "-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &readClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
	}
	markStorageTestPVC(cluster, readPVC)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(voterPVC, readPVC).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)

	gotRead := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(readPVC), gotRead))
	require.Equal(t, resource.MustParse("20Gi"), gotRead.Spec.Resources.Requests[corev1.ResourceStorage])

	gotVoter := &corev1.PersistentVolumeClaim{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(voterPVC), gotVoter))
	require.Equal(t, resource.MustParse("10Gi"), gotVoter.Spec.Resources.Requests[corev1.ResourceStorage])
}

func TestStorageReconciler_RejectsReadReplicaStorageSmallerThanVoterStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Storage: openbaov1alpha1.StorageConfig{
				Size: "20Gi",
			},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 1,
				Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
					Size: quantityPtr(resource.MustParse("10Gi")),
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := NewStorageReconciler(
		StorageDependencies{
			Resources: StorageResourceRuntime{Client: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.Error(t, err)
	require.Contains(t, err.Error(), "spec.readReplicas.storage.size cannot be smaller than spec.storage.size")
}

func TestStorageResizeRestartReconciler_RestartsFollowerPod(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-0",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	sts := bindStorageRestartTestPod(cluster, pod, pvc, cluster.Name)
	for _, tc := range []struct {
		name        string
		alreadyGone bool
	}{
		{name: "delete accepted"},
		{name: "Pod disappeared before deletion", alreadyGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, pod, sts).Build()
			recorder := events.NewFakeRecorder(10)
			var writer client.Client = c
			if tc.alreadyGone {
				writer = interceptor.NewClient(c, interceptor.Funcs{
					Delete: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						require.NoError(t, base.Delete(ctx, obj))
						return base.Delete(ctx, obj, opts...)
					},
				})
			}
			r := NewStorageResizeRestartReconciler(StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: writer, APIReader: c},
				Events:    StorageEventRuntime{Recorder: recorder},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, _ string) (StoragePodClient, error) {
						return &openbao.MockClusterActions{
							IsLeaderFunc: func(ctx context.Context) (bool, error) { return false, nil },
						}, nil
					},
				},
			})

			res, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Positive(t, res.RequeueAfter)
			err = c.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
			require.True(t, apierrors.IsNotFound(err), "expected resized Pod to be deleted, got %v", err)
			if tc.alreadyGone {
				require.Empty(t, recorder.Events)
				return
			}
			require.Len(t, recorder.Events, 1)
			require.Equal(t, "Normal PVCResizePodRestart Requested restart of Pod test-0 to complete filesystem resize", <-recorder.Events)
		})
	}
}

// A prepared upgrade waits for the filesystem resize, so only its lock may
// hold the restart.
func TestStorageResizeRestartReconciler_PreparedUpgrade(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	for _, tt := range []struct {
		name string
		lock *openbaov1alpha1.OperationLockStatus
	}{
		{name: "without the lock"},
		{name: "with the lock", lock: &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Initialized: true, Phase: openbaov1alpha1.ClusterPhaseUpgrading, OperationLock: tt.lock,
				},
			}
			cluster.Status.SetRollingPreparation(&openbaov1alpha1.RollingPreparation{Attempt: "prepared"})
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "data-test-0", Namespace: "default", Labels: map[string]string{constants.LabelOpenBaoCluster: "test"},
				},
				Status: corev1.PersistentVolumeClaimStatus{
					Conditions: []corev1.PersistentVolumeClaimCondition{
						{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
					},
				},
			}
			markStorageTestPVC(cluster, pvc)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-0", Namespace: "default"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			sts := bindStorageRestartTestPod(cluster, pod, pvc, cluster.Name)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, pod, sts).Build()

			r := NewStorageResizeRestartReconciler(StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: c, APIReader: c},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (StoragePodClient, error) {
						return &openbao.MockClusterActions{
							IsLeaderFunc: func(context.Context) (bool, error) { return false, nil },
						}, nil
					},
				},
			})
			_, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			err = c.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
			require.Equal(t, tt.lock == nil, apierrors.IsNotFound(err), "Pod deletion: %v", err)
		})
	}
}

func TestStorageResizeRestartReconciler_StepsDownLeaderFirst(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas:    3,
			Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-0",
			Namespace: "default",
			Labels: map[string]string{
				portopenbao.LabelActive: "true",
			},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	for _, scenario := range []struct {
		name           string
		change         string
		retained       bool
		unrelatedError bool
		wantStepDown   bool
	}{
		{name: "readiness check uses three published voters during a scale request", wantStepDown: true},
		{name: "retained serving revision", retained: true, wantStepDown: true},
		{name: "readiness check unavailable", change: "no readiness check"},
		{name: "waiting for readiness", change: "wait"},
		{name: "waiting for readiness with unrelated error", change: "wait", unrelatedError: true},
		{name: "Raft reports a different leader", change: "moved"},
		{name: "target redirects during authentication", change: "login redirect"},
		{name: "target became a standby before step-down", change: "redirect"},
		{name: "maintenance withdrawn", change: "maintenance"},
		{name: "resize completed", change: "claim"},
		{name: "leader changed", change: "pod"},
		{name: "rollout started", change: "owner"},
		{name: "upgrade started", change: "upgrade"},
		{name: "restore hold installed", change: "hold"},
		{name: "operation lock acquired", change: "lock"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			cluster, pod, pvc := cluster.DeepCopy(), pod.DeepCopy(), pvc.DeepCopy()
			setName := cluster.Name
			if scenario.retained {
				cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "blue"})
				setName += "-blue"
				pod.Name, pvc.Name = setName+"-0", "data-"+setName+"-0"
				pod.Labels[constants.LabelOpenBaoRevision] = "blue"
			}
			sts := bindStorageRestartTestPod(cluster, pod, pvc, setName)
			previous := &openbaov1alpha1.ControllerErrorStatus{Reason: constants.ReasonStorageRestartRequired}
			if scenario.unrelatedError {
				previous.Reason = constants.ReasonVoterScaleDownCheckFailed
			}
			cluster.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{LastError: previous}
			cluster.Spec.Replicas = 1 // The published StatefulSet still has three voters.
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, pod, sts).Build()
			guarded, steppedDown := false, false
			deps := StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: c, APIReader: c},
				Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, name string) (StoragePodClient, error) {
						require.Equal(t, pod.Name, name)
						return &openbao.MockClusterActions{
							IsLeaderFunc: func(context.Context) (bool, error) { return true, nil },
						}, nil
					},
				},
				Leaders: resizeLeaderRuntime(func(request *openbaov1alpha1.OpenBaoCluster, name string) (portopenbao.LeaderStepDown, error) {
					require.Equal(t, pod.Name, name)
					require.Same(t, cluster, request)
					require.EqualValues(t, 1, request.Spec.Replicas)
					if scenario.change == "login redirect" {
						return nil, portopenbao.NewAPIError("login", http.StatusTemporaryRedirect, nil)
					}
					if scenario.change == "moved" {
						return nil, nil
					}
					return &openbao.MockClusterActions{StepDownLeaderFunc: func(context.Context) error {
						require.True(t, guarded)
						if scenario.change == "redirect" {
							return portopenbao.NewAPIError("step-down", http.StatusTemporaryRedirect, nil)
						}
						steppedDown = true
						return nil
					}}, nil
				}),
			}
			if scenario.change != "no readiness check" {
				deps.RestartReadiness = resizeRestartReadiness{t: t, request: cluster, owner: sts, check: func(target string) error {
					require.EqualValues(t, 1, cluster.Spec.Replicas)
					require.EqualValues(t, 3, *sts.Spec.Replicas)
					require.Equal(t, pod.Name, target)
					guarded = true
					switch scenario.change {
					case "wait":
						return portworkload.ErrVoterRolloutWaiting
					case "maintenance", "upgrade", "hold", "lock":
						live := &openbaov1alpha1.OpenBaoCluster{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), live))
						switch scenario.change {
						case "maintenance":
							live.Spec.Maintenance.Enabled = false
						case "upgrade":
							live.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{}
						case "hold":
							live.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
						case "lock":
							live.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationBackup}
						}
						require.NoError(t, c.Update(ctx, live))
					case "claim":
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), pvc))
						pvc.Status.Conditions = nil
						require.NoError(t, c.Status().Update(ctx, pvc))
					case "pod":
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
						pod.Labels[portopenbao.LabelActive] = "false"
						require.NoError(t, c.Update(ctx, pod))
					case "owner":
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), sts))
						sts.Spec.Template.Spec.NodeSelector = map[string]string{"pool": "new"}
						require.NoError(t, c.Update(ctx, sts))
					}
					return nil
				}}
			}
			res, err := NewStorageResizeRestartReconciler(deps).Reconcile(ctx, logr.Discard(), cluster)
			if scenario.change == "no readiness check" {
				require.ErrorContains(t, err, "restart readiness is required")
			} else {
				require.NoError(t, err)
				require.Equal(t, scenario.change != "moved" && scenario.change != "login redirect", guarded)
				require.NotZero(t, res.RequeueAfter)
			}
			require.Equal(t, scenario.wantStepDown, steppedDown)
			if scenario.unrelatedError {
				require.Same(t, previous, cluster.Status.Workload.LastError)
			} else if scenario.change == "wait" {
				require.Nil(t, cluster.Status.Workload.LastError, "maintenance is enabled")
			}
			require.EqualValues(t, 1, cluster.Spec.Replicas)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		})
	}
}

func TestStorageResizeRestartReconciler_RequiresMaintenance(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)
	pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc).Build()

	r := NewStorageResizeRestartReconciler(
		StorageResizeRestartDependencies{
			Resources: StorageResourceRuntime{Client: c, APIReader: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
		},
	)

	_, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.Error(t, err)
	require.Contains(t, err.Error(), constants.ReasonStorageRestartRequired)

	require.NoError(t, c.Delete(t.Context(), pvc))
	_, err = r.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err, "a terminating claim cannot be restarted")
}

func TestStorageResizeRestartReconciler_PrefersReadReplicaPods(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas:    3,
			Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 1,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	voterPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-test-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, voterPVC)
	readPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-" + resourceidentity.ReadReplicaStatefulSetName(cluster) + "-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.LabelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, readPVC)
	voterPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-0", Namespace: "default"},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	readPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: resourceidentity.ReadReplicaStatefulSetName(cluster) + "-0", Namespace: "default"},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}

	voterSet := bindStorageRestartTestPod(cluster, voterPod, voterPVC, cluster.Name)
	readSet := bindStorageRestartTestPod(cluster, readPod, readPVC, resourceidentity.ReadReplicaStatefulSetName(cluster))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, voterPVC, readPVC, voterPod, readPod, voterSet, readSet).Build()
	var selectedPod string
	attempts := 0
	raft := &runtimeRaftStub{autopilotRuntimeStub{reconcileFunc: func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, portopenbao.AutopilotConfig) error {
		attempts++
		return operatorerrors.WrapTransientConnection(errors.New("Autopilot config unavailable"))
	}}}
	app := NewRuntimeApplications(RuntimeApplicationsConfig{
		Kubernetes: RuntimeKubernetesConfig{Client: c, APIReader: c, Scheme: scheme},
		OpenBao: RuntimeOpenBaoConfig{
			InitManager: runtimeInitManagerStub{}, Raft: raft,
			ClientForPod: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, podName string) (portopenbao.ClusterActions, error) {
				require.Equal(t, 2, attempts)
				selectedPod = podName
				return &openbao.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) { return false, nil }}, nil
			},
		},
	})

	// The fixtures already contain the StatefulSets and expanded claims.
	// Run the production steps after storage provisioning.
	cluster.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{}
	steps := app.config.WorkloadReconcilers[5:]
	disabled := cluster.DeepCopy()
	disabled.Spec.Maintenance.Enabled = false
	res, err := runWorkloadSteps(t.Context(), logr.Discard(), disabled, steps, nil, app.config.WorkloadPolicy)
	require.NoError(t, err)
	require.Equal(t, constants.RequeueShort, res.RequeueAfter, "maintenance warning must preserve the Autopilot retry")
	require.Equal(t, constants.ReasonStorageRestartRequired, disabled.Status.Workload.LastError.Reason)
	require.Empty(t, selectedPod)

	res, err = runWorkloadSteps(t.Context(), logr.Discard(), cluster, steps, nil, app.config.WorkloadPolicy)
	require.NoError(t, err)
	require.Equal(t, constants.RequeueShort, res.RequeueAfter)
	require.Equal(t, resourceidentity.ReadReplicaStatefulSetName(cluster)+"-0", selectedPod)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(readPod), &corev1.Pod{})))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(voterPod), &corev1.Pod{}))
}

func TestStorageResizeRestartReconciler_SkipsUnverifiedPod(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	tests := []struct {
		name   string
		change func(*corev1.Pod, *appsv1.StatefulSet)
	}{
		{
			name: "unrelated Pod",
			change: func(pod *corev1.Pod, _ *appsv1.StatefulSet) {
				pod.OwnerReferences = nil
			},
		},
		{
			name: "Pod missing protected managed labels",
			change: func(pod *corev1.Pod, _ *appsv1.StatefulSet) {
				delete(pod.Labels, constants.LabelAppManagedBy)
			},
		},
		{
			name: "replaced StatefulSet",
			change: func(_ *corev1.Pod, sts *appsv1.StatefulSet) {
				sts.UID = "replacement-statefulset"
			},
		},
		{
			name: "StatefulSet controlled by another cluster",
			change: func(_ *corev1.Pod, sts *appsv1.StatefulSet) {
				sts.OwnerReferences[0].UID = "another-cluster"
			},
		},
		{
			name: "missing StatefulSet provenance annotation",
			change: func(_ *corev1.Pod, sts *appsv1.StatefulSet) {
				delete(sts.Annotations, constants.AnnotationOpenBaoOwnerUID)
			},
		},
		{
			name: "different data claim",
			change: func(pod *corev1.Pod, _ *appsv1.StatefulSet) {
				pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "another-claim"
			},
		},
		{
			name: "data claim not mounted by OpenBao",
			change: func(pod *corev1.Pod, _ *appsv1.StatefulSet) {
				pod.Spec.Containers[0].VolumeMounts = nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "data-test-0", Namespace: cluster.Namespace,
					Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name},
				},
				Status: corev1.PersistentVolumeClaimStatus{
					Conditions: []corev1.PersistentVolumeClaimCondition{
						{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
					},
				},
			}
			markStorageTestPVC(cluster, pvc)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-0", Namespace: cluster.Namespace},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			sts := bindStorageRestartTestPod(cluster, pod, pvc, cluster.Name)

			// A cached copy alone must not authorize the restart.
			cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, sts, pod).Build()
			tt.change(pod, sts)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, sts, pod).Build()
			attemptedProbe := false
			r := NewStorageResizeRestartReconciler(StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: cached, APIReader: reader},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (StoragePodClient, error) {
						attemptedProbe = true
						return &openbao.MockClusterActions{}, nil
					},
				},
			})
			_, err := r.Reconcile(ctx, logr.Discard(), cluster)
			require.NoError(t, err)
			require.False(t, attemptedProbe, "unverified Pod must not receive a leadership probe")
			require.NoError(t, cached.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		})
	}
}

func TestStorageResizeRestartReconciler_WaitsForTerminatingVoter(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	for _, tt := range []struct {
		name        string
		terminating string
		verified    bool
	}{
		{name: "verified Pod sorts first", terminating: "test-0", verified: true},
		{name: "verified Pod sorts last", terminating: "test-1", verified: true},
		{name: "unverified Pod does not block", terminating: "test-0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Replicas:    3,
					Maintenance: &openbaov1alpha1.MaintenanceConfig{Enabled: true},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
			}

			var sts *appsv1.StatefulSet
			podNames := []string{"test-0", "test-1"}
			objects := make([]client.Object, 0, 2+2*len(podNames))
			objects = append(objects, cluster)
			for _, name := range podNames {
				pvc := &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: "data-" + name, Namespace: cluster.Namespace,
						Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Conditions: []corev1.PersistentVolumeClaimCondition{
							{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
						},
					},
				}
				markStorageTestPVC(cluster, pvc)
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace},
					Status: corev1.PodStatus{
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				}
				sts = bindStorageRestartTestPod(cluster, pod, pvc, cluster.Name)
				if name == tt.terminating {
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					pod.Finalizers = []string{"example.com/test-hold"}
					if !tt.verified {
						pod.OwnerReferences = nil
					}
				}
				objects = append(objects, pvc, pod)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, sts)...).Build()
			var probed []string
			r := NewStorageResizeRestartReconciler(StorageResizeRestartDependencies{
				RestartReadiness: resizeRestartReadiness{t: t, request: cluster, owner: sts},
				Resources:        StorageResourceRuntime{Client: c, APIReader: c},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, name string) (StoragePodClient, error) {
						probed = append(probed, name)
						return &openbao.MockClusterActions{
							IsLeaderFunc: func(context.Context) (bool, error) { return false, nil },
						}, nil
					},
				},
			})
			result, err := r.Reconcile(ctx, logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, storageRequeueShort, result.RequeueAfter)
			if tt.verified {
				require.Empty(t, probed)
				for _, name := range podNames {
					key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
					require.NoError(t, c.Get(ctx, key, &corev1.Pod{}))
				}
			} else {
				require.Equal(t, []string{"test-1"}, probed)
				key := client.ObjectKey{Namespace: cluster.Namespace, Name: "test-1"}
				err := c.Get(ctx, key, &corev1.Pod{})
				require.True(t, apierrors.IsNotFound(err), "expected resized Pod to be deleted, got %v", err)
			}
		})
	}
}

type resizeLeaderRuntime func(*openbaov1alpha1.OpenBaoCluster, string) (portopenbao.LeaderStepDown, error)

func (r resizeLeaderRuntime) PrepareVoterStepDown(_ context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) (portopenbao.LeaderStepDown, error) {
	return r(cluster, name)
}

type resizeRestartReadiness struct {
	t       *testing.T
	request *openbaov1alpha1.OpenBaoCluster
	owner   *appsv1.StatefulSet
	check   func(string) error
}

func (g resizeRestartReadiness) ReconcileVoterRestartReadiness(_ context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, target string, isLeader bool) error {
	g.t.Helper()
	require.Same(g.t, g.request, cluster)
	require.Equal(g.t, g.owner.UID, sts.UID)
	require.Equal(g.t, g.owner.Spec.Replicas, sts.Spec.Replicas)
	require.NotEmpty(g.t, target)
	if g.check != nil {
		require.True(g.t, isLeader)
		return g.check(target)
	}
	require.False(g.t, isLeader)
	return nil
}

func bindStorageRestartTestPod(
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
	pvc *corev1.PersistentVolumeClaim,
	setName string,
) *appsv1.StatefulSet {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: setName, Namespace: cluster.Namespace, UID: types.UID(setName + "-uid"),
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
	}}
	replicas := max(cluster.Spec.Replicas, 1)
	sts.Spec.Replicas = &replicas
	sts.Spec.ServiceName = resourceidentity.HeadlessServiceName(cluster)
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = "stable", "stable"
	pod.UID = types.UID(pod.Name + "-uid")
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	for key, value := range resourceidentity.Labels(cluster) {
		pod.Labels[key] = value
	}
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	pod.Spec.Volumes = []corev1.Volume{{
		Name: constants.VolumeData,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
		},
	}}
	pod.Spec.Containers = []corev1.Container{{
		Name:         constants.ContainerBao,
		VolumeMounts: []corev1.VolumeMount{{Name: constants.VolumeData, MountPath: constants.PathData}},
	}}
	return sts
}

func quantityPtr(q resource.Quantity) *resource.Quantity {
	return &q
}

func markStorageTestPVC(cluster *openbaov1alpha1.OpenBaoCluster, pvc *corev1.PersistentVolumeClaim) {
	if cluster.UID == "" {
		cluster.UID = types.UID(cluster.Name + "-uid")
	}
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	pvc.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
}
