package workload

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

const maintenanceAnnotationEnabledValue = "true"

// RevokeOwnedMaintenance removes existing grants without publishing Pod
// templates. Labels narrow the search. Controller references establish ownership.
func (m *Manager) RevokeOwnedMaintenance(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return m.syncOwnedMaintenance(ctx, cluster, false)
}

// A key mismatch can stop the voter before the reader is reconciled. Keep
// maintenance access current on both pools without changing either template.
func (m *Manager) holdStaticUnseal(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, cause error) error {
	enabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	if err := m.syncOwnedMaintenance(ctx, cluster, enabled); err != nil {
		return errors.Join(cause, fmt.Errorf("sync maintenance during static unseal recovery: %w", err))
	}
	return cause
}

func (m *Manager) syncOwnedMaintenance(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, enabled bool) error {
	if cluster.UID == "" {
		return nil
	}
	namespace := client.InNamespace(cluster.Namespace)
	labels := client.MatchingLabels(resourceidentity.Labels(cluster))
	var sets appsv1.StatefulSetList
	if err := m.reader.List(ctx, &sets, namespace, labels); err != nil {
		return fmt.Errorf("list StatefulSets: %w", err)
	}

	var errs []error
	owned := make(map[string]*appsv1.StatefulSet)
	for i := range sets.Items {
		set := &sets.Items[i]
		if !canSyncSetMaintenance(cluster, set, enabled) {
			continue
		}
		if err := m.patchOwnedMaintenance(ctx, set, enabled); err != nil {
			errs = append(errs, err)
			if enabled {
				continue
			}
		}
		owned[set.Name] = set
	}
	if len(owned) == 0 {
		return errors.Join(errs...)
	}

	var pods corev1.PodList
	if err := m.reader.List(ctx, &pods, namespace, labels); err != nil {
		return errors.Join(append(errs, fmt.Errorf("list Pods: %w", err))...)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOfNoCopy(pod)
		if ref == nil || (enabled && !pod.DeletionTimestamp.IsZero()) {
			continue
		}
		set, found := owned[ref.Name]
		if !found || !resourceownership.HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
			continue
		}
		if err := m.patchOwnedMaintenance(ctx, pod, enabled); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// The list already selects the cluster's managed labels. A static key hold
// grants access only to the current voter and reader, never to old revisions.
func canSyncSetMaintenance(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, enabled bool) bool {
	gvk := openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")
	reader := set.Name == resourceidentity.ReadReplicaStatefulSetName(cluster)
	if enabled {
		return set.DeletionTimestamp.IsZero() && resourceownership.HasManagedControllerOwnerProof(set, cluster, gvk) &&
			(reader || set.Name == statefulSetNameWithRevision(cluster, BlueGreenActiveRevision(cluster)))
	}
	if !resourceownership.HasExactControllerOwnerReference(set, cluster, gvk) {
		return false
	}
	if _, stamped := set.Annotations[constants.AnnotationOpenBaoOwnerUID]; stamped {
		return resourceownership.HasOwnerUIDAnnotation(set, cluster)
	}
	// A legacy pool can have an Azure recreation grant before it has an owner UID.
	return reader || set.Name == statefulSetNameWithRevision(cluster, BlueGreenStableRevision(cluster))
}

func (m *Manager) patchOwnedMaintenance(ctx context.Context, original client.Object, enabled bool) error {
	value, present := original.GetAnnotations()[constants.AnnotationMaintenance]
	if (enabled && value == maintenanceAnnotationEnabledValue) || (!enabled && !present) {
		return nil
	}
	desired, ok := original.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy %T for maintenance update", original)
	}
	if enabled {
		annotations := desired.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
		desired.SetAnnotations(annotations)
	} else {
		delete(desired.GetAnnotations(), constants.AnnotationMaintenance)
	}
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, desired, patch); err != nil {
		return fmt.Errorf("update maintenance on %T %s/%s: %w", desired, desired.GetNamespace(), desired.GetName(), err)
	}
	return nil
}

func (m *Manager) reconcileMaintenanceAnnotationsForPods(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) error {
	if cluster == nil {
		return nil
	}

	enabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled

	var pods corev1.PodList
	if err := m.client.List(ctx, &pods,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(resourceidentity.PodSelectorLabelsForPoolWithRevision(cluster, spec.Pool, spec.Revision)),
	); err != nil {
		return fmt.Errorf("failed to list pods: %w", err)
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}

		original := pod.DeepCopy()
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}

		if enabled {
			pod.Annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
		} else {
			delete(pod.Annotations, constants.AnnotationMaintenance)
		}

		if reflect.DeepEqual(original.Annotations, pod.Annotations) {
			continue
		}

		if err := m.client.Patch(ctx, pod, client.MergeFrom(original)); err != nil {
			return fmt.Errorf("failed to patch pod %s/%s maintenance annotation: %w", pod.Namespace, pod.Name, err)
		}
		logger.V(1).Info("Patched pod maintenance annotation", "pod", pod.Name, "enabled", enabled)
	}

	return nil
}

// GuardAzureWorkloadIdentityStatefulSet holds an existing StatefulSet whose Azure workload
// identity token projection disagrees with the cluster spec. Its recreation deletes the
// StatefulSet in maintenance mode, which admission allows only once the maintenance
// annotation is on it, so the annotation is kept current on the StatefulSet and its Pods
// while the rest of the workload is held.
func (m *Manager) GuardAzureWorkloadIdentityStatefulSet(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, spec StatefulSetSpec) error {
	holdErr := CheckAzureWorkloadIdentityStatefulSet(cluster, existing)
	if holdErr == nil {
		return nil
	}
	if err := m.reconcileMaintenanceAnnotationForStatefulSet(ctx, cluster, existing); err != nil {
		return err
	}
	if err := m.reconcileMaintenanceAnnotationsForPods(ctx, logger, cluster, spec); err != nil {
		return fmt.Errorf("failed to reconcile maintenance annotations for OpenBaoCluster %s/%s pods: %w", cluster.Namespace, cluster.Name, err)
	}
	return holdErr
}

func (m *Manager) reconcileMaintenanceAnnotationForStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) error {
	enabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	value, present := existing.Annotations[constants.AnnotationMaintenance]
	if (enabled && value == maintenanceAnnotationEnabledValue) || (!enabled && !present) {
		return nil
	}
	if err := resourceownership.RequireOwnerProof("change workload StatefulSet maintenance annotation", existing, cluster); err != nil {
		return err
	}

	return m.patchOwnedMaintenance(ctx, existing, enabled)
}
