package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1unstructured "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Manager reconciles workload-owned resources for an OpenBaoCluster.
type Manager struct {
	client         client.Client
	reader         client.Reader
	scheme         *runtime.Scheme
	platform       string
	raftMembership portopenbao.RaftMembershipReader
	readPodVersion PodVersionReader
	recorder       events.EventRecorder
	checkScaleDown func(context.Context, *openbaov1alpha1.OpenBaoCluster) error
}

func NewManager(c client.Client, scheme *runtime.Scheme, platform string) *Manager {
	return &Manager{client: c, reader: c, scheme: scheme, platform: platform}
}

func (m *Manager) WithReader(reader client.Reader) *Manager {
	if reader != nil {
		m.reader = reader
	}
	return m
}

// WithScaleDownCheck lets infrastructure confirm a prepared reduction
// after workload preparation and before writing a smaller replica count.
func (m *Manager) WithScaleDownCheck(check func(context.Context, *openbaov1alpha1.OpenBaoCluster) error) *Manager {
	m.checkScaleDown = check
	return m
}

func (m *Manager) needsScaleDownCheck(existing *appsv1.StatefulSet, replicas int32) bool {
	return m.checkScaleDown != nil && existing.Spec.Replicas != nil && replicas < *existing.Spec.Replicas
}

// WithRaftMembershipReader configures the authenticated voter rollout observer.
func (m *Manager) WithRaftMembershipReader(reader portopenbao.RaftMembershipReader) *Manager {
	m.raftMembership = reader
	return m
}

// WithRecorder configures rollout progress events.
func (m *Manager) WithRecorder(recorder events.EventRecorder) *Manager {
	m.recorder = recorder
	return m
}

func (m *Manager) EnsureBlueGreenStatus(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) {
	EnsureBlueGreenStatus(ctx, logger, m.reader, cluster)
}

func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, configContent string, spec StatefulSetSpec) error {
	if spec.SkipReconciliation {
		logger.Info("Skipping StatefulSet reconciliation per spec", "reason", "skip flag set")
		return nil
	}

	if spec.Pool == "" {
		spec.Pool = constants.LabelValueOpenBaoWorkloadPoolVoter
	}

	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter && cluster != nil && spec.Replicas != cluster.Spec.Replicas {
		logger.V(1).Info(
			"Applying staged StatefulSet replica count",
			"statefulset", statefulSetNameForSpec(cluster, spec),
			"clusterDesiredReplicas", cluster.Spec.Replicas,
			"appliedStatefulSetReplicas", spec.Replicas,
		)
	}

	if err := m.EnsureStatefulSet(ctx, logger, cluster, configContent, spec); err != nil {
		return err
	}

	if err := m.ensurePodDisruptionBudget(ctx, logger, cluster, spec); err != nil {
		return err
	}

	return nil
}

func (m *Manager) DeleteStatefulSetIfExists(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) error {
	name := statefulSetNameForSpec(cluster, spec)
	return m.deleteOwnedObjectIfExists(ctx, logger, cluster, name, &appsv1.StatefulSet{}, "StatefulSet", "statefulset", spec.Pool)
}

func (m *Manager) DeleteConfigMapIfExists(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) error {
	cmName := configMapNameForSpec(cluster, spec)
	return m.deleteOwnedObjectIfExists(ctx, logger, cluster, cmName, &corev1.ConfigMap{}, "ConfigMap", "configmap", spec.Pool)
}

func (m *Manager) deleteOwnedObjectIfExists(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, name string, obj client.Object, kind, logKey, pool string) error {
	if name == "" {
		return nil
	}

	if err := m.client.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get %s %s/%s for deletion: %w", kind, cluster.Namespace, name, err)
	}
	if err := resourceownership.RequireOwnerProof("delete workload "+kind, obj, cluster); err != nil {
		return err
	}

	uid := obj.GetUID()
	if err := m.client.Delete(ctx, obj, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete %s %s/%s: %w", kind, cluster.Namespace, name, err)
	}

	logger.Info("Deleted "+kind, logKey, name, "pool", pool)
	return nil
}

func (m *Manager) ensureConfigMapWithName(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, cmName string, configContent string) error {
	if cmName == "" {
		return fmt.Errorf("config ConfigMap name is required")
	}

	configMap := workloadConfigMap(cluster, cmName, map[string]string{configFileName: configContent})
	if err := resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, configMap); err != nil {
		return fmt.Errorf("failed to ensure config ConfigMap %s/%s: %w", cluster.Namespace, cmName, err)
	}

	return nil
}

func workloadConfigMap(cluster *openbaov1alpha1.OpenBaoCluster, cmName string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: cluster.Namespace,
			Labels:    resourceidentity.Labels(cluster),
		},
		Data: data,
	}
}

func (m *Manager) applyStatefulSet(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, sts *appsv1.StatefulSet,
) error {
	blueGreen := portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen
	decrement := m.needsScaleDownCheck(existing, *sts.Spec.Replicas)
	if blueGreen && !decrement {
		return resourceapply.ApplyOwned(ctx, m.client, m.scheme, cluster, sts)
	}

	resolvedCluster, err := resourceapply.ResolveOwnerIdentity(ctx, m.client, cluster)
	if err != nil {
		return err
	}
	if err := resourceapply.EnsureOwnedResourceManageable(ctx, m.client, resolvedCluster, sts); err != nil {
		return err
	}
	// The ownership check reads the StatefulSet again. A newer version
	// can already carry a different partition and digest source.
	if !blueGreen && sts.Annotations[constants.AnnotationVoterTemplateVersion] != "" &&
		(existing.UID != sts.UID || existing.ResourceVersion != sts.ResourceVersion) {
		return apierrors.NewConflict(appsv1.Resource("statefulsets"), sts.Name, fmt.Errorf("voter StatefulSet changed before template apply"))
	}
	if err := resourceapply.PrepareOwned(sts, resolvedCluster, m.scheme); err != nil {
		return err
	}
	var obj client.Object = sts
	if !blueGreen {
		// AdminOps owns the rolling partition. Keep it out of the workload apply.
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sts)
		if err != nil {
			return fmt.Errorf("failed to convert StatefulSet to unstructured: %w", err)
		}
		if spec, ok := u["spec"].(map[string]any); ok {
			delete(spec, "updateStrategy")
		}
		unstructuredObj := &metav1unstructured.Unstructured{Object: u}
		gvk := sts.GetObjectKind().GroupVersionKind()
		if gvk.Empty() {
			gvk, err = m.client.GroupVersionKindFor(sts)
			if err != nil {
				return fmt.Errorf("failed to resolve GVK for StatefulSet: %w", err)
			}
		}
		unstructuredObj.SetGroupVersionKind(gvk)
		obj = unstructuredObj
	}
	if decrement {
		// Restore can take the lock during the ownership read above.
		if err := m.checkScaleDown(ctx, cluster); err != nil {
			return err
		}
	}
	response, err := resourceapply.ApplyObserved(ctx, m.client, obj, "")
	if err != nil {
		return err
	}
	if err := m.clearRetiredVoterAnnotations(ctx, sts, response); err != nil {
		return err
	}
	return resourceapply.EnsureOwnedResourceProofStamped(ctx, m.client, m.scheme, resolvedCluster, response)
}

// The partition patch can own annotations that the workload manager omits
// from server-side apply. Clear them after the template commits. The returned
// resource version protects any subsequent handoff.
func (m *Manager) clearRetiredVoterAnnotations(ctx context.Context, desired *appsv1.StatefulSet, applied client.Object) error {
	if desired.Annotations[constants.AnnotationVoterTemplateVersion] == "" {
		return nil
	}
	annotations := applied.GetAnnotations()
	var retired []string
	for _, key := range []string{constants.AnnotationVoterDigestSource, constants.AnnotationVoterHandoffGeneration} {
		if _, ok := annotations[key]; ok && desired.Annotations[key] == "" {
			retired = append(retired, key)
		}
	}
	if len(retired) == 0 {
		return nil
	}
	before, ok := applied.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("cannot copy applied voter StatefulSet %T", applied)
	}
	for _, key := range retired {
		delete(annotations, key)
	}
	applied.SetAnnotations(annotations)
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, applied, patch, client.FieldOwner(constants.FieldOwnerVoterRollout)); err != nil {
		return fmt.Errorf("clear retired voter annotations: %w", err)
	}
	return nil
}
