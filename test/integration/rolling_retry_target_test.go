//go:build integration

package integration

import (
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestRollingRetryRequiresObservedRenderedTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		oldSource    bool
		unobserved   bool
		wrongImage   bool
		missingImage bool
	}{
		{name: "verified digest"},
		{name: "old source generation", oldSource: true},
		{name: "unobserved StatefulSet", unobserved: true},
		{name: "current observed wrong template image", wrongImage: true},
		{name: "missing resolved image", missingImage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, "retry-target")
			cluster.Spec.ImageVerification = &openbaov1alpha1.ImageVerificationConfig{
				Enabled: true, FailurePolicy: constants.ImageVerificationFailurePolicyBlock,
			}
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
				JWTAuthRole: "upgrade", Requests: &openbaov1alpha1.UpgradeRequestConfig{Retry: "retry-now"},
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.Initialized = true
				status.CurrentVersion = testPreviousOpenBaoVersion
			})
			controller := newControllerClient(t)
			mutateStatus := adminopsstatus.NewMutator(controller, controller)
			require.NoError(t, mutateStatus(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
				obj.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
					ExecutionID: "initial-execution",
					FromVersion: obj.Status.CurrentVersion, TargetVersion: obj.Spec.Version, CurrentPartition: 3,
					Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
				}
				return nil
			}, adminops.RespectOwnership))
			sourceGeneration := cluster.Generation
			if tc.oldSource {
				sourceGeneration--
			}
			labels := map[string]string{"app": cluster.Name}
			resolvedImage := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: cluster.Name, Namespace: namespace,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
					Annotations: map[string]string{
						constants.AnnotationClusterGeneration: strconv.FormatInt(sourceGeneration, 10),
						constants.AnnotationResolvedMainImage: resolvedImage,
						constants.AnnotationVoterRetryHold:    "true",
					},
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: cluster.Name, Replicas: ptr.To(int32(3)),
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType},
					Selector:       &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{
							Name: constants.ContainerBao, Image: resolvedImage,
						}}},
					},
				},
			}
			if tc.missingImage {
				delete(sts.Annotations, constants.AnnotationResolvedMainImage)
			}
			require.NoError(t, k8sClient.Create(ctx, sts))
			if tc.wrongImage {
				// Image drift advances the StatefulSet generation but retains its
				// current cluster-generation and resolved-image annotations.
				sts.Spec.Template.Spec.Containers[0].Image = "openbao/openbao:old"
				require.NoError(t, k8sClient.Update(ctx, sts))
			}
			if !tc.unobserved {
				sts.Status.ObservedGeneration = sts.Generation
				sts.Status.UpdateRevision = "target"
				require.NoError(t, k8sClient.Status().Update(ctx, sts))
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: cluster.Name + "-2", Namespace: namespace,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
					Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: "old"},
					Finalizers:      []string{"test.openbao.org/retain"},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "openbao/openbao:old"}}},
			}
			require.NoError(t, k8sClient.Create(ctx, pod))
			manager := rolling.NewManager(controller, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").
				WithAdminOpsStatusMutator(mutateStatus)
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
			stored := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			if tc.oldSource || tc.unobserved || tc.wrongImage || tc.missingImage {
				require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
				require.Nil(t, pod.DeletionTimestamp)
				require.NotNil(t, stored.Status.Upgrade.Failure)
				require.Equal(t, "initial-execution", stored.Status.Upgrade.ExecutionID)
				require.NotEmpty(t, upgrade.PendingRetry(stored))
				return
			}
			// A current rendered target reaches the Raft gate. Without its
			// authenticated reader, retry preserves both the Pod and failure.
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			require.ErrorContains(t, err, "authenticated Raft voter rollout guard is unavailable")
			require.Nil(t, pod.DeletionTimestamp)
			require.NotNil(t, stored.Status.Upgrade.Failure)
			require.Equal(t, "initial-execution", stored.Status.Upgrade.ExecutionID)
			require.NotEmpty(t, upgrade.PendingRetry(stored))
		})
	}
}

func TestScaleDownRetryPublication(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		replicas  int32
		partition int32
	}{
		{name: "settled", replicas: 3},
		{name: "mixed", replicas: 5, partition: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, tt.replicas)
			cluster := f.cluster
			cluster.Spec.Version = scaleDownTargetVersion
			cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
				JWTAuthRole: "upgrade", Requests: &openbaov1alpha1.UpgradeRequestConfig{Retry: "retry-now"},
			}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			sts := f.reconcile(t)
			simulateVoterRollout(t, f.operator, f.original, sts, tt.partition, cluster.Spec.Version)
			if tt.partition == 0 {
				sts.Status.CurrentRevision = sts.Status.UpdateRevision
				sts.Status.CurrentReplicas = tt.replicas
				require.NoError(t, k8sClient.Status().Update(ctx, sts))
			}
			mutate := adminopsstatus.NewMutator(f.operator, f.operator)
			require.NoError(t, mutate(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
				obj.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
					ExecutionID: "failed-execution", CurrentPartition: tt.partition,
					FromVersion: obj.Status.CurrentVersion, TargetVersion: obj.Spec.Version,
					Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
				}
				return nil
			}, adminops.RespectOwnership))
			key := client.ObjectKeyFromObject(cluster)
			retry := func() error {
				t.Helper()
				require.NoError(t, k8sClient.Get(ctx, key, cluster))
				guard := workload.NewManager(f.operator, k8sScheme, "").WithRaftMembershipReader(f.raft)
				manager := rolling.NewManager(f.operator, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").
					WithAdminOpsStatusMutator(mutate).WithVoterRolloutGuard(guard)
				_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
				require.NoError(t, k8sClient.Get(ctx, key, sts))
				return err
			}
			require.ErrorContains(t, retry(), "has not observed the rendered retry target")
			require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, sts))

			// A replica edit advances the generation while AdminOps owns OnDelete.
			require.NoError(t, k8sClient.Get(ctx, key, cluster))
			cluster.Spec.Replicas = tt.replicas - 2
			require.NoError(t, k8sClient.Update(ctx, cluster))
			held := f.reconcile(t)
			require.Equal(t, strconv.FormatInt(cluster.Generation, 10), held.Annotations[constants.AnnotationClusterGeneration])
			require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, held.Spec.UpdateStrategy.Type)
			require.Equal(t, tt.replicas, *held.Spec.Replicas)
			require.ErrorContains(t, retry(), "awaiting a fresh Autopilot observation")
			observation := sts.Annotations[constants.AnnotationVoterRolloutObservation]
			require.NotEmpty(t, observation)
			require.Equal(t, observation, f.reconcile(t).Annotations[constants.AnnotationVoterRolloutObservation])
			f.raft.index++
			err := retry()
			require.Empty(t, f.raft.steps)
			require.Equal(t, tt.replicas, *sts.Spec.Replicas)
			if tt.partition > 0 {
				require.ErrorContains(t, err, "waiting for the reset voter")
				require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
				pod := &corev1.Pod{}
				key.Name += "-1"
				require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, pod)))
				return
			}
			// Envtest has no OpenBao server for the health check after retry acceptance.
			require.ErrorIs(t, err, operatorerrors.ErrTransientClusterState)
			require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
			require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
			require.NoError(t, k8sClient.Get(ctx, key, cluster))
			require.Empty(t, upgrade.PendingRetry(cluster))
			require.NotEqual(t, "failed-execution", cluster.Status.Upgrade.ExecutionID)
			require.NotNil(t, cluster.Status.Upgrade.Inputs)
			require.Equal(t, tt.replicas, cluster.Status.Upgrade.Inputs.Replicas)
			require.Equal(t, tt.replicas-2, cluster.Spec.Replicas)
		})
	}
}
