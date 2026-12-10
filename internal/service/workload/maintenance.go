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

// ReconcileOwnedMaintenance updates maintenance authorization independently of workload templates.
// It does not update Pod templates or grant access to resources based only on labels.
func (m *Manager) ReconcileOwnedMaintenance(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.UID == "" {
		return nil // No workload can be verified as owned by a cluster without a UID.
	}
	enabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	namespace := client.InNamespace(cluster.Namespace)
	labels := client.MatchingLabels(resourceidentity.Labels(cluster))
	var sets appsv1.StatefulSetList
	if err := m.reader.List(ctx, &sets, namespace, labels); err != nil {
		return fmt.Errorf("failed to list StatefulSets: %w", err)
	}

	var errs []error
	owned := make(map[string]*appsv1.StatefulSet)
	for i := range sets.Items {
		set := &sets.Items[i]
		if !resourceownership.HasManagedControllerOwnerProof(set, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
			continue
		}
		owned[set.Name] = set
		if err := m.patchOwnedMaintenance(ctx, set, set.DeepCopy(), enabled); err != nil {
			errs = append(errs, err)
		}
	}
	if len(owned) == 0 {
		return nil
	}

	var pods corev1.PodList
	if err := m.reader.List(ctx, &pods, namespace, labels); err != nil {
		return errors.Join(append(errs, fmt.Errorf("failed to list pods: %w", err))...)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOfNoCopy(pod)
		if ref == nil {
			continue
		}
		set, found := owned[ref.Name]
		if !found || !resourceownership.HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
			continue
		}
		if err := m.patchOwnedMaintenance(ctx, pod, pod.DeepCopy(), enabled); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) patchOwnedMaintenance(ctx context.Context, original, desired client.Object, enabled bool) error {
	annotations := desired.GetAnnotations()
	value, present := annotations[constants.AnnotationMaintenance]
	if (enabled && value == maintenanceAnnotationEnabledValue) || (!enabled && !present) {
		return nil
	}
	if enabled {
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
	} else {
		delete(annotations, constants.AnnotationMaintenance)
	}
	desired.SetAnnotations(annotations)
	// Refuse to patch when the observed resource or its ownership has changed.
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, desired, patch); err != nil {
		return fmt.Errorf("failed to patch maintenance annotation on %T %s/%s: %w", desired, desired.GetNamespace(), desired.GetName(), err)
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

	original := existing.DeepCopy()
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	if enabled {
		existing.Annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
	} else {
		delete(existing.Annotations, constants.AnnotationMaintenance)
	}
	if err := m.client.Patch(ctx, existing, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("failed to patch StatefulSet %s/%s maintenance annotation: %w", existing.Namespace, existing.Name, err)
	}
	return nil
}
