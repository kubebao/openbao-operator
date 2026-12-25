//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	clusterapp "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	testopenbao "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	initmanager "github.com/kubebao/openbao-operator/internal/service/init"
)

type resizeRaft struct {
	*rolloutScaleDownRaft
	readScaleDownRecorder
	configReconciles int
	stateErr         error
}

func (r *resizeRaft) ReadRaftAutopilotState(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (*portopenbao.RaftAutopilotStateResponse, error) {
	if r.stateErr != nil {
		return nil, r.stateErr
	}
	return r.rolloutScaleDownRaft.ReadRaftAutopilotState(ctx, logger, cluster)
}

func (*resizeRaft) PrepareVoterStepDown(
	context.Context, *openbaov1alpha1.OpenBaoCluster, string,
) (portopenbao.LeaderStepDown, error) {
	return nil, nil
}

func (r *resizeRaft) ReconcileAutopilotConfig(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) error {
	r.configReconciles++
	return nil
}

// Run the workload steps in production order. A storage requeue would
// prevent the voter rollout reconciler from advancing the partition.
func TestVoterResizeRestart(t *testing.T) {
	t.Run("wait for the other voters", func(t *testing.T) {
		f := newVoterResizeFixture(t, 0, "voters-1")
		sibling := &corev1.Pod{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: f.sts.Namespace, Name: "voters-2"}, sibling))
		sibling.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, k8sClient.Status().Update(ctx, sibling))
		f.reconcile()
		f.requireTargetKept(t)

		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sibling), sibling))
		sibling.Status.Conditions[0].Status = corev1.ConditionTrue
		require.NoError(t, k8sClient.Status().Update(ctx, sibling))
		before := f.raft.configReconciles
		f.reconcile()
		f.requireTargetKept(t)
		f.reconcile() // A new controller with the same sample cannot release a voter.
		f.requireTargetKept(t)
		require.Equal(t, before+2, f.raft.configReconciles, "resize waits must allow Autopilot health thresholds to change")
		require.NotEmpty(t, f.sts.Annotations[constants.AnnotationVoterRolloutObservation])

		f.raft.stateErr = portopenbao.NewAPIError("Autopilot state", http.StatusTemporaryRedirect, nil)
		require.Positive(t, f.reconcile())
		f.requireTargetKept(t)
		require.Empty(t, f.sts.Annotations[constants.AnnotationVoterRolloutObservation])
		f.raft.stateErr = nil
		f.raft.index++
		f.reconcile() // The sample from before the redirect no longer counts.
		f.requireTargetKept(t)
		f.raft.index++
		f.reconcile()
		pod := &corev1.Pod{}
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), pod)
		require.True(t, apierrors.IsNotFound(err) || (err == nil && pod.DeletionTimestamp != nil),
			"expected a healthy resize restart after fresh Raft observations, got %v", err)
	})

	t.Run("a standby probe disagrees with the Raft leader", func(t *testing.T) {
		f := newVoterResizeFixture(t, 0, "voters-0")
		f.reconcile()
		f.requireTargetKept(t)
		f.raft.index++ // Even a fresh sample cannot authorize deletion of the leader.
		f.reconcile()
		f.requireTargetKept(t)
	})

	t.Run("let the ordinary rollout advance", func(t *testing.T) {
		f := newVoterResizeFixture(t, 2, "voters-1")
		f.reconcile()
		f.requireTargetKept(t)
		require.EqualValues(t, 2, *f.sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		f.raft.index++
		f.reconcile()
		f.requireTargetKept(t)
		require.EqualValues(t, 1, *f.sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	})
}

type voterResizeFixture struct {
	sts       *appsv1.StatefulSet
	target    *corev1.Pod
	raft      *resizeRaft
	reconcile func() time.Duration
}

func (f *voterResizeFixture) requireTargetKept(t *testing.T) {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), pod))
	require.Equal(t, f.target.UID, pod.UID)
	require.Nil(t, pod.DeletionTimestamp)
}

func newVoterResizeFixture(t *testing.T, partition int32, podName string) *voterResizeFixture {
	t.Helper()
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Replicas = 3
	cluster.Spec.Version = scaleDownInitialVersion
	cluster.Spec.Image = "openbao/openbao:" + scaleDownInitialVersion
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createUnsealKey(t, cluster)
	updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
		status.Initialized = true
		status.CurrentVersion = cluster.Spec.Version
	})
	operator := newControllerClient(t)
	raft := &resizeRaft{rolloutScaleDownRaft: &rolloutScaleDownRaft{voters: 3, index: 2000}}
	sts := &appsv1.StatefulSet{}
	reconcile := func() time.Duration {
		t.Helper()
		app := clusterapp.NewRuntimeApplications(clusterapp.RuntimeApplicationsConfig{
			Kubernetes: clusterapp.RuntimeKubernetesConfig{
				Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
			},
			OIDC: clusterapp.RuntimeOIDCConfig{Issuer: cfg.Host, DiscoveryURL: cfg.Host, DiscoveryCAPEM: string(cfg.CAData)},
			OpenBao: clusterapp.RuntimeOpenBaoConfig{
				InitManager: &initmanager.Manager{}, Raft: raft,
				ClientForPod: func(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (portopenbao.ClusterActions, error) {
					return &testopenbao.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) {
						return false, nil
					}}, nil
				},
			},
		})
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		result, err := app.ReconcileWorkload(ctx, logr.Discard(), cluster.DeepCopy(), cluster, nil)
		require.NoError(t, err)
		require.Nil(t, cluster.Status.Workload.LastError)
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts))
		return result.RequeueAfter
	}
	reconcile()
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3,
		UpdatedReplicas: 3, CurrentRevision: "old", UpdateRevision: "old",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	original := sts.DeepCopy()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	reconcile()
	simulateVoterRollout(t, operator, original, sts, partition, scaleDownInitialVersion)
	if partition == 0 {
		sts.Status.CurrentRevision, sts.Status.CurrentReplicas = sts.Status.UpdateRevision, 3
		require.NoError(t, k8sClient.Status().Update(ctx, sts))
	}

	creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	pvc := newManagedStatefulSetPVC(cluster.Namespace, cluster.Name, "data-"+podName)
	pvc.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(cluster.Spec.Storage.Size)
	require.NoError(t, creator.Create(ctx, pvc))
	pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
		Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue,
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))

	target := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: podName}, target))
	return &voterResizeFixture{sts: sts, target: target, raft: raft, reconcile: reconcile}
}

func TestStorageResizeRestartRealAPI(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	for _, scenario := range []struct {
		name             string
		changeAfterProbe bool
		lockDuringCheck  bool
	}{
		{name: "restart observed Pod"},
		{name: "reject changed Pod version", changeAfterProbe: true},
		{name: "backup acquires the lock during the final claim read", lockDuringCheck: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, "resize")
			cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.Initialized = true
			})

			operator := newControllerClient(t)
			creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
			labels := resourceidentity.Labels(cluster)
			pvc := newManagedStatefulSetPVC(namespace, cluster.Name, "data-resize-0")
			pvc.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			require.NoError(t, creator.Create(ctx, pvc))
			pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
				Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue,
			}}
			require.NoError(t, k8sClient.Status().Update(ctx, pvc))

			spec := corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To(int64(0)),
				Containers: []corev1.Container{{
					Name: constants.ContainerBao, Image: testOpenBaoImage244,
					VolumeMounts: []corev1.VolumeMount{{Name: constants.VolumeData, MountPath: constants.PathData}},
				}},
				Volumes: []corev1.Volume{{
					Name: constants.VolumeData,
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}},
			}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: cluster.Name, Namespace: namespace, Labels: labels,
					Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")),
					},
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: cluster.Name,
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
			require.NoError(t, creator.Create(ctx, pod))
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			require.NoError(t, k8sClient.Status().Update(ctx, pod))

			deps := clusterapp.StorageResizeRestartDependencies{
				Resources: clusterapp.StorageResourceRuntime{Client: operator, APIReader: operator},
				Pods: clusterapp.StoragePodRuntime{
					ClientForPodFunc: func(
						_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, podName string,
					) (clusterapp.StoragePodClient, error) {
						require.Equal(t, pod.Name, podName)
						return &testopenbao.MockClusterActions{
							IsLeaderFunc: func(ctx context.Context) (bool, error) {
								if scenario.changeAfterProbe {
									updated := pod.DeepCopy()
									updated.Status.Conditions[0].Reason = "ReadinessRechecked"
									require.NoError(t, k8sClient.Status().Update(ctx, updated))
								}
								return false, nil
							},
						}, nil
					},
				},
			}
			if scenario.lockDuringCheck {
				deps.Resources.APIReader = interceptor.NewClient(operator, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
						obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
							updateClusterStatus(t, cluster.DeepCopy(), func(status *openbaov1alpha1.OpenBaoClusterStatus) {
								status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationBackup}
							})
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			result, err := clusterapp.ReconcileStorageResizeRestart(ctx, logr.Discard(), cluster, deps)
			current := &corev1.Pod{}
			getErr := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), current)
			switch {
			case scenario.lockDuringCheck:
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.NoError(t, getErr)
				require.Nil(t, current.DeletionTimestamp)
			case scenario.changeAfterProbe:
				require.True(t, apierrors.IsConflict(err), "expected delete precondition conflict, got %v", err)
				require.NoError(t, getErr)
				require.True(t, current.DeletionTimestamp.IsZero(), "Pod must not be deleted")
			default:
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.True(t, apierrors.IsNotFound(getErr), "expected resized Pod to be deleted, got %v", getErr)
			}
		})
	}
}
