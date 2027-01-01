package workload

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RestoreHandoffBlockedError reports an operator-defined handoff precondition.
// Its message contains no provider data and can be shown in restore status.
type RestoreHandoffBlockedError struct{ Message string }

func (e *RestoreHandoffBlockedError) Error() string { return e.Message }

// ApplyRestoreHandoff switches the retained target to OnDelete before writing
// the ConfigMap and Pod template. The caller renders configContent without
// the restore-origin restriction, keeps the hold and controls Pod deletion.
func (m *Manager) ApplyRestoreHandoff(ctx context.Context, cluster *api.OpenBaoCluster, statefulSetUID types.UID, configContent string) (configHash string, err error) {
	if cluster.Annotations[constants.AnnotationRestoreOrigin] == "" || cluster.Annotations[constants.AnnotationRestoreHold] == "" ||
		cluster.Spec.Replicas != 1 || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) != 0 {
		return "", &RestoreHandoffBlockedError{Message: "restore handoff requires a held, fresh single-voter target"}
	}

	sts, err := m.freezeRestoreTarget(ctx, cluster, statefulSetUID)
	if err != nil {
		return "", err
	}
	if err := m.ensureConfigMapWithName(ctx, cluster, configMapNameForSpec(cluster, StatefulSetSpec{}), configContent); err != nil {
		return "", err
	}

	before := sts.DeepCopy()
	// Only restore the managed projection. Preserve admission-locked fields.
	template := &sts.Spec.Template
	pod := &template.Spec
	bao := portworkload.FindContainer(pod.Containers, constants.ContainerBao)
	if bao == nil {
		return "", &RestoreHandoffBlockedError{Message: "restore handoff requires the OpenBao container"}
	}
	access := serviceAccountProjection()
	if _, ok := portworkload.FindVolume(pod.Volumes, access.volume.Name); !ok {
		pod.Volumes = append(pod.Volumes, access.volume)
	}
	if _, ok := portworkload.FindVolumeMount(bao.VolumeMounts, access.mount.Name); !ok {
		bao.VolumeMounts = append(bao.VolumeMounts, access.mount)
	}
	pod.EnableServiceLinks = ptr.To(true)
	configHash = computeConfigHash(configContent)
	metav1.SetMetaDataAnnotation(&template.ObjectMeta, configHashAnnotation, configHash)
	if !apiequality.Semantic.DeepEqual(before.Spec, sts.Spec) {
		if err := m.client.Patch(ctx, sts, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return "", err
		}
	}
	return configHash, nil
}

// Freeze automatic rollouts before publishing config. Use the returned
// StatefulSet resource version for the subsequent projection patch.
func (m *Manager) freezeRestoreTarget(ctx context.Context, cluster *api.OpenBaoCluster, statefulSetUID types.UID) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), sts); err != nil {
		return nil, err
	}
	if statefulSetUID == "" || sts.UID != statefulSetUID || !metav1.IsControlledBy(sts, cluster) ||
		sts.DeletionTimestamp != nil || ptr.Deref(sts.Spec.Replicas, 0) != 1 {
		return nil, &RestoreHandoffBlockedError{Message: "restore handoff requires the recorded target StatefulSet"}
	}
	if err := validateAuditFileStoragePodMounts(&sts.Spec.Template.Spec); err != nil {
		return nil, &RestoreHandoffBlockedError{Message: err.Error()}
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts, nil
	}
	before := sts.DeepCopy()
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	return sts, m.client.Patch(ctx, sts, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
