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

func nextPodNeedingFSResizeRestart(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pvcs []corev1.PersistentVolumeClaim,
) (*corev1.Pod, error) {
	claimsByPod := make(map[string]string)
	for i := range pvcs {
		pvc := &pvcs[i]
		if !pvcHasFileSystemResizePending(pvc) {
			continue
		}
		if podName, ok := podNameForDataPVC(pvc.Name); ok && podName != "" {
			claimsByPod[podName] = pvc.Name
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

	var followerCandidate, leaderCandidate *corev1.Pod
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

		verified, err := verifyResizeRestartTarget(ctx, reader, cluster, pod, claimsByPod[candidatePodName])
		if err != nil {
			if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
				return nil, operatorerrors.WrapTransientKubernetesAPI(err)
			}
			return nil, err
		}
		if !verified {
			continue
		}
		// A verified resize Pod can still report Ready after deletion starts.
		// Return it so reconciliation waits rather than restarting another Pod.
		if !pod.DeletionTimestamp.IsZero() {
			return pod, nil
		}

		active, present, _ := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if present && active {
			leaderCandidate = pod
			continue
		}

		if followerCandidate == nil {
			followerCandidate = pod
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
) (bool, error) {
	if pod.UID == "" || pod.ResourceVersion == "" ||
		pod.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator ||
		pod.Labels[constants.LabelOpenBaoCluster] != cluster.Name ||
		!podMountsResizeDataClaim(pod, claimName) {
		return false, nil
	}

	owner := metav1.GetControllerOfNoCopy(pod)
	stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
	if owner == nil || owner.APIVersion != stsGVK.GroupVersion().String() || owner.Kind != stsGVK.Kind ||
		owner.Name == "" || owner.UID == "" {
		return false, nil
	}

	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, sts); err != nil {
		return false, client.IgnoreNotFound(fmt.Errorf("read StatefulSet owner of PVC resize restart Pod %s/%s: %w", pod.Namespace, pod.Name, err))
	}
	return sts.DeletionTimestamp.IsZero() &&
		resourceownership.HasExactControllerOwnerReference(pod, sts, stsGVK) &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")), nil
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
	if pvc == nil {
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
