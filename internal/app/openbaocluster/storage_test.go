package openbaocluster

import (
	"context"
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

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	openbao "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, pod, sts).Build()

	r := NewStorageResizeRestartReconciler(
		StorageResizeRestartDependencies{
			Resources: StorageResourceRuntime{Client: c, APIReader: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
			Pods: StoragePodRuntime{
				ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, _ string) (StoragePodClient, error) {
					return &openbao.MockClusterActions{
						IsLeaderFunc: func(ctx context.Context) (bool, error) { return false, nil },
					}, nil
				},
			},
		},
	)

	res, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.NotZero(t, res.RequeueAfter)

	got := &corev1.Pod{}
	err = c.Get(context.Background(), client.ObjectKeyFromObject(pod), got)
	require.True(t, apierrors.IsNotFound(err), "expected resized Pod to be deleted, got %v", err)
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
				labelOpenBaoCluster: "test",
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

	sts := bindStorageRestartTestPod(cluster, pod, pvc, cluster.Name)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, pvc, pod, sts).Build()

	stepDownCalled := 0
	r := NewStorageResizeRestartReconciler(
		StorageResizeRestartDependencies{
			Resources: StorageResourceRuntime{Client: c, APIReader: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
			Pods: StoragePodRuntime{
				ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, _ string) (StoragePodClient, error) {
					return &openbao.MockClusterActions{
						IsLeaderFunc: func(ctx context.Context) (bool, error) { return true, nil },
						StepDownLeaderFunc: func(ctx context.Context) error {
							stepDownCalled++
							return nil
						},
					}, nil
				},
			},
		},
	)

	res, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.NotZero(t, res.RequeueAfter)
	require.Equal(t, 1, stepDownCalled)

	got := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(pod), got))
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
				labelOpenBaoCluster: "test",
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
	}
	markStorageTestPVC(cluster, pvc)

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
}

func TestStorageResizeRestartReconciler_PrefersReadReplicaPods(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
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
				labelOpenBaoCluster: "test",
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
				labelOpenBaoCluster: "test",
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
	r := NewStorageResizeRestartReconciler(
		StorageResizeRestartDependencies{
			Resources: StorageResourceRuntime{Client: c, APIReader: c},
			Events:    StorageEventRuntime{Recorder: events.NewFakeRecorder(10)},
			Pods: StoragePodRuntime{
				ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, podName string) (StoragePodClient, error) {
					selectedPod = podName
					return &openbao.MockClusterActions{
						IsLeaderFunc: func(ctx context.Context) (bool, error) { return false, nil },
					}, nil
				},
			},
		},
	)

	res, err := r.Reconcile(context.Background(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.NotZero(t, res.RequeueAfter)
	require.Equal(t, resourceidentity.ReadReplicaStatefulSetName(cluster)+"-0", selectedPod)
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
					Labels: map[string]string{labelOpenBaoCluster: cluster.Name},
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
			_, err := ReconcileStorageResizeRestart(ctx, logr.Discard(), cluster, StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: cached, APIReader: reader},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (StoragePodClient, error) {
						attemptedProbe = true
						return &openbao.MockClusterActions{}, nil
					},
				},
			})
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
						Labels: map[string]string{labelOpenBaoCluster: cluster.Name},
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
			result, err := ReconcileStorageResizeRestart(ctx, logr.Discard(), cluster, StorageResizeRestartDependencies{
				Resources: StorageResourceRuntime{Client: c, APIReader: c},
				Pods: StoragePodRuntime{
					ClientForPodFunc: func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, name string) (StoragePodClient, error) {
						probed = append(probed, name)
						return &openbao.MockClusterActions{
							IsLeaderFunc: func(context.Context) (bool, error) { return false, nil },
						}, nil
					},
				},
			})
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
