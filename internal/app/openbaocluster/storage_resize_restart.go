package openbaocluster

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	upgradesvc "github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func anyPVCFileSystemResizePending(pvcs []corev1.PersistentVolumeClaim) bool {
	for i := range pvcs {
		if pvcHasFileSystemResizePending(&pvcs[i]) {
			return true
		}
	}
	return false
}

type resizeRestartTarget struct {
	claim *corev1.PersistentVolumeClaim
	pod   *corev1.Pod
	owner *appsv1.StatefulSet
}

func nextPodNeedingFSResizeRestart(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pvcs []corev1.PersistentVolumeClaim,
) (*resizeRestartTarget, error) {
	claimsByPod := make(map[string]*corev1.PersistentVolumeClaim)
	for i := range pvcs {
		pvc := &pvcs[i]
		if !pvcHasFileSystemResizePending(pvc) {
			continue
		}
		if podName, ok := podNameForDataPVC(pvc.Name); ok && podName != "" {
			claimsByPod[podName] = pvc
		}
	}

	var wantRev string
	if upgradesvc.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen {
		wantRev = workloadsvc.BlueGreenActiveRevision(cluster)
	}

	candidates := slices.Collect(maps.Keys(claimsByPod))

	sort.Slice(candidates, func(i, j int) bool {
		poolI := pvcRestartPoolPriority(cluster, candidates[i])
		poolJ := pvcRestartPoolPriority(cluster, candidates[j])
		if poolI != poolJ {
			return poolI < poolJ
		}
		oi, okI := podOrdinal(candidates[i])
		oj, okJ := podOrdinal(candidates[j])
		if okI && okJ {
			return oi < oj
		}
		if okI {
			return true
		}
		if okJ {
			return false
		}
		return candidates[i] < candidates[j]
	})

	var followerCandidate, leaderCandidate *resizeRestartTarget
	for _, candidatePodName := range candidates {
		pod := &corev1.Pod{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: candidatePodName}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
				return nil, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("failed to get pod %s/%s for filesystem resize restart: %w", cluster.Namespace, candidatePodName, err))
			}
			return nil, fmt.Errorf("failed to get pod %s/%s for filesystem resize restart: %w", cluster.Namespace, candidatePodName, err)
		}

		if wantRev != "" {
			if gotRev := strings.TrimSpace(pod.Labels[labelOpenBaoRevision]); gotRev != wantRev {
				continue
			}
		}

		owner, err := verifyResizeRestartTarget(ctx, reader, cluster, pod, claimsByPod[candidatePodName].Name)
		if err != nil {
			if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
				return nil, operatorerrors.WrapTransientKubernetesAPI(err)
			}
			return nil, err
		}
		if owner == nil || (owner.Name != portworkload.StableVoterStatefulSetName(cluster) && owner.Name != resourceidentity.ReadReplicaStatefulSetName(cluster)) {
			continue
		}
		target := &resizeRestartTarget{pod: pod, owner: owner, claim: claimsByPod[candidatePodName]}
		// A verified resize Pod can still report Ready after deletion starts.
		// Return it so reconciliation waits rather than restarting another Pod.
		if !pod.DeletionTimestamp.IsZero() {
			return target, nil
		}

		active, present, _ := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if present && active {
			leaderCandidate = target
			continue
		}

		if followerCandidate == nil {
			followerCandidate = target
		}
	}

	if followerCandidate != nil {
		return followerCandidate, nil
	}
	return leaderCandidate, nil
}

// verifyResizeRestartTarget treats the PVC-derived name only as a lookup hint.
func verifyResizeRestartTarget(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
	claimName string,
) (*appsv1.StatefulSet, error) {
	if pod.UID == "" || pod.ResourceVersion == "" ||
		pod.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator ||
		pod.Labels[constants.LabelOpenBaoCluster] != cluster.Name ||
		!podMountsResizeDataClaim(pod, claimName) {
		return nil, nil
	}

	owner := metav1.GetControllerOfNoCopy(pod)
	stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
	if owner == nil || owner.APIVersion != stsGVK.GroupVersion().String() || owner.Kind != stsGVK.Kind ||
		owner.Name == "" || owner.UID == "" {
		return nil, nil
	}

	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, sts); err != nil {
		return nil, client.IgnoreNotFound(fmt.Errorf("read StatefulSet owner of PVC resize restart Pod %s/%s: %w", pod.Namespace, pod.Name, err))
	}
	if !sts.DeletionTimestamp.IsZero() ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, stsGVK) ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, nil
	}
	return sts, nil
}

func podMountsResizeDataClaim(pod *corev1.Pod, claimName string) bool {
	hasClaim := slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == constants.VolumeData && volume.PersistentVolumeClaim != nil &&
			volume.PersistentVolumeClaim.ClaimName == claimName
	})
	if !hasClaim {
		return false
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == constants.ContainerBao {
			return slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
				return mount.Name == constants.VolumeData
			})
		}
	}
	return false
}

func pvcRestartPoolPriority(cluster *openbaov1alpha1.OpenBaoCluster, podName string) int {
	if cluster != nil {
		readPrefix := resourceidentity.ReadReplicaStatefulSetName(cluster) + "-"
		if strings.HasPrefix(strings.TrimSpace(podName), readPrefix) {
			return 0
		}
	}
	return 1
}

func clientForPod(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	factory StoragePodClientFactory,
) (StoragePodClient, error) {
	if factory != nil {
		return factory(ctx, cluster, podName)
	}
	return nil, fmt.Errorf("OpenBao pod client factory is not configured")
}

func pvcHasFileSystemResizePending(pvc *corev1.PersistentVolumeClaim) bool {
	if pvc == nil || pvc.DeletionTimestamp != nil {
		return false
	}
	for i := range pvc.Status.Conditions {
		c := pvc.Status.Conditions[i]
		if c.Type == corev1.PersistentVolumeClaimFileSystemResizePending && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func podNameForDataPVC(pvcName string) (string, bool) {
	if !strings.HasPrefix(pvcName, storageVolumeDataPrefix) {
		return "", false
	}
	return strings.TrimPrefix(pvcName, storageVolumeDataPrefix), true
}

func podOrdinal(podName string) (int, bool) {
	podName = strings.TrimSpace(podName)
	if podName == "" {
		return 0, false
	}
	idx := strings.LastIndex(podName, "-")
	if idx < 0 || idx == len(podName)-1 {
		return 0, false
	}
	raw := podName[idx+1:]
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isPodReady(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Status.Conditions {
		c := pod.Status.Conditions[i]
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// A Raft observation and a leader probe can outlive the resize request.
// Confirm maintenance and the pending claim before disrupting the Pod.
func (target *resizeRestartTarget) stillPending(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, stepDown bool) (bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(target.claim), pvc); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if pvc.UID != target.claim.UID || !pvcHasFileSystemResizePending(pvc) || !resourceownership.HasOwnerProof(pvc, cluster) {
		return false, nil
	}
	owner := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(target.owner), owner); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if owner.UID != target.owner.UID || owner.ResourceVersion != target.owner.ResourceVersion {
		return false, nil
	}
	// Delete uses UID and resourceVersion preconditions for the target Pod.
	if stepDown {
		pod := &corev1.Pod{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(target.pod), pod); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if pod.UID != target.pod.UID || pod.ResourceVersion != target.pod.ResourceVersion {
			return false, nil
		}
	}

	// Read the operation lock last. Resize observes the lock but does not own it.
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if live.UID != cluster.UID || live.Generation != cluster.Generation || live.DeletionTimestamp != nil ||
		portworkload.StableVoterStatefulSetName(live) != portworkload.StableVoterStatefulSetName(cluster) ||
		!live.Status.Initialized || live.Spec.Paused || live.Spec.Maintenance == nil || !live.Spec.Maintenance.Enabled ||
		resizeRestartBlocked(live) {
		return false, nil
	}
	return true, nil
}

// A restore hold or an operation lock can change without a new generation.
func resizeRestartBlocked(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if cluster.Annotations[constants.AnnotationRestoreHold] != "" || cluster.Status.OperationLock != nil {
		return true
	}
	if recovery := cluster.Status.BreakGlass; recovery != nil && recovery.Active && cluster.Spec.BreakGlassAck != recovery.Nonce {
		return true
	}
	return cluster.Status.Upgrade != nil || cluster.Status.Phase == openbaov1alpha1.ClusterPhaseUpgrading ||
		(cluster.Status.BlueGreen != nil && cluster.Status.BlueGreen.Phase != "" && cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseIdle)
}
