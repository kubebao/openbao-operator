package resourceapply

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

// ApplyObserved creates an object observed as absent or applies to its recorded
// UID and resource version. Call EnsureOwnedResourceManageable before this write
// when ownership is required. Conflicts require a fresh observation and check.
func ApplyObserved(ctx context.Context, c client.Client, obj client.Object, fieldOwner string) (client.Object, error) {
	if fieldOwner == "" {
		fieldOwner = constants.FieldOwnerOpenBaoOperator
	}
	if obj.GetResourceVersion() == "" {
		if obj.GetUID() != "" {
			return nil, fmt.Errorf("cannot update resource %s/%s without its observed resource version", obj.GetNamespace(), obj.GetName())
		}
		if err := c.Create(ctx, obj, client.FieldOwner(fieldOwner)); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return nil, operatorerrors.WrapTransientClusterState(fmt.Errorf("resource %s/%s appeared after observing absence: %w", obj.GetNamespace(), obj.GetName(), err))
			}
			return nil, fmt.Errorf("failed to create resource %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
		}
		if err := PromoteCreateOwnership(ctx, c, obj, fieldOwner); err != nil {
			return nil, err
		}
		return obj, nil
	}
	if err := PromoteCreateOwnership(ctx, c, obj, fieldOwner); err != nil {
		return nil, err
	}
	applyConfig, response, err := kube.ToApplyConfigurationWithResponse(obj, c)
	if err != nil {
		return nil, fmt.Errorf("failed to convert object to ApplyConfiguration: %w", err)
	}
	if err := c.Apply(ctx, applyConfig, client.ForceOwnership, client.FieldOwner(fieldOwner)); err != nil {
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
			return nil, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("failed to apply resource %s/%s: %w", obj.GetNamespace(), obj.GetName(), err))
		}
		return nil, fmt.Errorf("failed to apply resource %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return response, nil
}

var podTemplate = fieldpath.MakePrefixMatcherOrDie("spec", "template")

// PromoteCreateOwnership recovers an interrupted Create before an apply
// or a dry run. Move only this manager's Update fields to Apply so omissions
// remove them. Also take over the Pod template of a StatefulSet that the 0.7 API
// migration recreated. Keep the returned resource version and clear managedFields.
func PromoteCreateOwnership(ctx context.Context, c client.Client, obj client.Object, fieldOwner string) error {
	defer obj.SetManagedFields(nil)
	for _, entry := range obj.GetManagedFields() {
		if entry.Operation != metav1.ManagedFieldsOperationUpdate {
			continue
		}
		take, _, err := splitOwnership(obj, entry, fieldOwner)
		if err != nil {
			return err
		}
		if !take.Empty() {
			return promoteFields(ctx, c, obj, entry.APIVersion, fieldOwner)
		}
	}
	return nil
}

// splitOwnership returns the fields that fieldOwner takes and those that stay
// with their manager. The migration keeps its annotations, because they can
// record an unfinished rollout.
func splitOwnership(obj client.Object, entry metav1.ManagedFieldsEntry, fieldOwner string) (take, keep *fieldpath.Set, err error) {
	take, keep = fieldpath.NewSet(), fieldpath.NewSet()
	if entry.Subresource != "" || entry.Manager != fieldOwner && entry.Manager != constants.FieldOwnerAPIMigration {
		return take, keep, nil
	}
	if entry.FieldsV1 == nil {
		return nil, nil, fmt.Errorf("resource %s/%s has incomplete field ownership", obj.GetNamespace(), obj.GetName())
	}
	if err := take.FromJSON(entry.FieldsV1.GetRawReader()); err != nil {
		return nil, nil, fmt.Errorf("failed to decode field ownership for %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	if entry.Manager == constants.FieldOwnerAPIMigration {
		template := take.FilterIncludeMatches(podTemplate)
		take, keep = template, take.RecursiveDifference(template)
	}
	return take, keep, nil
}

func promoteFields(ctx context.Context, c client.Client, obj client.Object, apiVersion, fieldOwner string) error {
	fields := fieldpath.NewSet()
	promoted := metav1.ManagedFieldsEntry{Manager: fieldOwner, APIVersion: apiVersion, FieldsType: "FieldsV1"}
	var retained []metav1.ManagedFieldsEntry
	for _, entry := range obj.GetManagedFields() {
		if entry.APIVersion != apiVersion {
			retained = append(retained, entry)
			continue
		}
		take, keep, err := splitOwnership(obj, entry, fieldOwner)
		if err != nil {
			return err
		}
		if take.Empty() {
			retained = append(retained, entry)
			continue
		}
		fields, promoted.Time = fields.Union(take), entry.Time
		if !keep.Empty() {
			raw, err := keep.ToJSON()
			if err != nil {
				return fmt.Errorf("failed to encode field ownership: %w", err)
			}
			entry.FieldsV1 = metav1.NewFieldsV1(string(raw))
			retained = append(retained, entry)
		}
	}
	raw, err := fields.ToJSON()
	if err != nil {
		return fmt.Errorf("failed to encode field ownership: %w", err)
	}
	promoted.Operation = metav1.ManagedFieldsOperationApply
	promoted.FieldsV1 = metav1.NewFieldsV1(string(raw))
	retained = append(retained, promoted)
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"uid": obj.GetUID(), "resourceVersion": obj.GetResourceVersion(), "managedFields": retained,
	}})
	if err != nil {
		return fmt.Errorf("failed to encode field ownership patch: %w", err)
	}
	response := obj.DeepCopyObject().(client.Object)
	if err := c.Patch(ctx, response, client.RawPatch(types.MergePatchType, patch)); err != nil {
		wrapped := fmt.Errorf("failed to promote create field ownership for %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return operatorerrors.WrapTransientKubernetesAPI(wrapped)
		}
		return wrapped
	}
	obj.SetResourceVersion(response.GetResourceVersion())
	return nil
}
