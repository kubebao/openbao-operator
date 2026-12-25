package workload

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const maintenanceAnnotationEnabledValue = "true"

// ReconcileOwnedMaintenance updates maintenance authorization independently of workload templates.
// It does not update Pod templates or grant access to resources based only on names or labels.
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

	// A failed read of one pool must not leave the grants of another in place.
	unlisted, err := m.unlistedPools(ctx, cluster, sets.Items)
	errs := []error{err}
	owned := make(map[string]*appsv1.StatefulSet)
	pools := append(sets.Items, unlisted...)
	for i := range pools {
		set := &pools[i]
		if !resourceownership.HasManagedControllerOwnerProof(set, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) ||
			(enabled && hasConflictingIdentity(set, cluster)) {
			continue
		}
		if err := m.patchOwnedMaintenance(ctx, set, set.DeepCopy(), enabled); err != nil {
			errs = append(errs, err)
			if enabled {
				continue // The set can have been replaced. Its old UID must not grant access to a Pod.
			}
		}
		owned[set.Name] = set
	}
	if len(owned) == 0 {
		return errors.Join(errs...)
	}

	var pods corev1.PodList
	if err := m.reader.List(ctx, &pods, namespace, labels); err != nil {
		return errors.Join(append(errs, fmt.Errorf("failed to list pods: %w", err))...)
	}
	candidates := pods.Items
	for _, set := range owned {
		unlisted, err := m.unlistedPods(ctx, cluster, set, pods.Items)
		errs, candidates = append(errs, err), append(candidates, unlisted...)
	}
	for i := range candidates {
		pod := &candidates[i]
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

// unlistedPools reads the pools that the label selector missed. It uses only the
// names that the spec and status give, and returns them without an ownership check.
func (m *Manager) unlistedPools(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, listed []appsv1.StatefulSet,
) ([]appsv1.StatefulSet, error) {
	seen := make(map[string]bool, len(listed))
	for i := range listed {
		seen[listed[i].Name] = true
	}
	voter := resourceidentity.VoterStatefulSetName(cluster, portworkload.ResolveVoterTopology(cluster).ActiveRevision)
	var pools []appsv1.StatefulSet
	var errs []error
	for _, name := range append(portworkload.SurvivingPoolNames(cluster), voter) {
		if seen[name] {
			continue
		}
		seen[name] = true
		var set appsv1.StatefulSet
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &set); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("failed to get StatefulSet %s/%s: %w", cluster.Namespace, name, err))
			}
			continue
		}
		pools = append(pools, set)
	}
	return pools, errors.Join(errs...)
}

// unlistedPods reads the Pods of a verified pool that the label selector missed.
// A name proves nothing, so the caller must check the controller of each Pod.
func (m *Manager) unlistedPods(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, listed []corev1.Pod,
) ([]corev1.Pod, error) {
	if !resourceownership.HasManagedControllerOwnerProof(set, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, nil
	}
	seen := make(map[string]bool, len(listed))
	for i := range listed {
		seen[listed[i].Name] = true
	}
	enabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	first := int32(0)
	if set.Spec.Ordinals != nil {
		first = set.Spec.Ordinals.Start
	}
	var pods []corev1.Pod
	var errs []error
	// During a scale down, status still counts the Pods above the new size.
	for i := range max(ptr.Deref(set.Spec.Replicas, 1), set.Status.Replicas) {
		name := fmt.Sprintf("%s-%d", set.Name, first+i)
		if seen[name] {
			continue
		}
		var pod corev1.Pod
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: name}, &pod); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("failed to get Pod %s/%s: %w", set.Namespace, name, err))
			}
			continue
		}
		if !enabled || !hasConflictingIdentity(&pod, cluster) {
			pods = append(pods, pod)
		}
	}
	return pods, errors.Join(errs...)
}

// hasConflictingIdentity reports whether an identity label names something else.
// A missing label is not a conflict.
func hasConflictingIdentity(obj client.Object, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	labels := obj.GetLabels()
	for key, want := range resourceidentity.Labels(cluster) {
		if got, found := labels[key]; found && got != want {
			return true
		}
	}
	return false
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

func (m *Manager) reconcileMaintenanceAnnotationsForPods(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	spec StatefulSetSpec,
	set *appsv1.StatefulSet,
) error {
	// A newly created StatefulSet needs an observed UID before we can verify its Pods.
	if cluster == nil || set == nil || set.UID == "" {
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
	// A failed read of one Pod must not leave the grants of the others unchanged.
	unlisted, lookupErr := m.unlistedPods(ctx, cluster, set, pods.Items)
	candidates := append(pods.Items, unlisted...)
	for i := range candidates {
		pod := &candidates[i]
		if pod.DeletionTimestamp != nil {
			continue
		}

		// Job Pods can carry the same workload identity labels as server Pods.
		if !resourceownership.HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
			logger.V(1).Info("Skipping maintenance for Pod outside the StatefulSet", "pod", pod.Name, "statefulset", set.Name)
			continue
		}
		if err := m.patchOwnedMaintenance(ctx, pod, pod.DeepCopy(), enabled); err != nil {
			return errors.Join(lookupErr, err)
		}
	}

	return lookupErr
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
	if err := m.reconcileMaintenanceAnnotationsForPods(ctx, logger, cluster, spec, existing); err != nil {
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
