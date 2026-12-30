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
	readTopology   func(context.Context, *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error)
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

// WithTopologyReader supplies the live cluster after checking the operation
// and pool selection. Recovery also compares its original installation.
func (m *Manager) WithTopologyReader(read func(context.Context, *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error)) *Manager {
	m.readTopology = read
	return m
}

func (m *Manager) checkTopology(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster) error {
	if m.readTopology == nil {
		return nil
	}
	_, err := m.readTopology(ctx, c)
	return err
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

func (m *Manager) publishPool(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet, spec StatefulSetSpec, content string,
) (*appsv1.StatefulSet, error) {
	if err := m.checkStatefulSetPrerequisites(ctx, cluster); err != nil {
		return nil, err
	}
	name := configMapNameForSpec(cluster, spec)
	var rollback *corev1.ConfigMap
	var err error
	if cluster.Annotations[constants.AnnotationRestoreOrigin] == "" {
		rollback, err = m.stageConfig(ctx, cluster, existing, name, content)
	} else {
		err = m.ensureConfigMapWithName(ctx, cluster, name, content)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to ensure config ConfigMap for StatefulSet %s/%s: %w", cluster.Namespace, desired.Name, err)
	}
	// A claim or a Pod may have appeared while the source was staged.
	if existing == nil {
		if err := m.checkPoolRecreation(ctx, cluster, desired.Name, spec, content); err != nil {
			return nil, err
		}
	}
	applied, err := m.applyStatefulSet(ctx, m.client, cluster, existing, desired)
	if err != nil {
		cleanup := m.discardRejectedConfig(ctx, existing, rollback, err)
		return nil, fmt.Errorf("failed to ensure StatefulSet %s/%s: %w", cluster.Namespace, desired.Name, errors.Join(err, cleanup))
	}
	return applied, m.clearRetiredVoterAnnotations(ctx, desired, applied)
}

func (m *Manager) applyStatefulSet(
	ctx context.Context, writer client.Client, cluster *openbaov1alpha1.OpenBaoCluster, existing, desired *appsv1.StatefulSet,
) (*appsv1.StatefulSet, error) {
	if err := resourceapply.PrepareOwned(desired, cluster, m.scheme); err != nil {
		return nil, err
	}
	obj, err := publicationObject(existing, desired)
	if err != nil {
		return nil, err
	}
	response, err := resourceapply.ApplyObserved(ctx, writer, obj, "")
	if err != nil {
		return nil, err
	}
	if created, ok := response.(*appsv1.StatefulSet); ok {
		return created, nil
	}
	u, ok := response.(*metav1unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("unexpected StatefulSet response %T", response)
	}
	sts := &appsv1.StatefulSet{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, sts); err != nil {
		return nil, fmt.Errorf("decode StatefulSet response: %w", err)
	}
	return sts, nil
}

// A missing observation permits Create only. On updates, keep the fields
// already owned by the operator at their observed values. Omitting replicas
// from a previous apply can silently reset the count to one.
func publicationObject(existing, desired *appsv1.StatefulSet) (client.Object, error) {
	portworkload.SetImagePullPolicies(existing, &desired.Spec.Template.Spec)
	desired.TypeMeta = metav1.TypeMeta{Kind: "StatefulSet", APIVersion: appsv1.SchemeGroupVersion.String()}
	if existing != nil {
		desired.UID, desired.ResourceVersion = existing.UID, existing.ResourceVersion
		desired.ManagedFields = existing.ManagedFields
		desired.Spec.ServiceName = existing.Spec.ServiceName
		desired.Spec.Selector = existing.Spec.Selector
		desired.Spec.VolumeClaimTemplates = existing.Spec.VolumeClaimTemplates
		desired.Spec.Replicas = existing.Spec.Replicas
	}
	// A BlueGreen pool starts with OnDelete. RollingUpdate uses the API
	// default at creation and the independently guarded partition thereafter.
	if desired.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return desired, nil
	}
	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return nil, fmt.Errorf("encode StatefulSet publication: %w", err)
	}
	metav1unstructured.RemoveNestedField(fields, "spec", "updateStrategy")
	return &metav1unstructured.Unstructured{Object: fields}, nil
}

// The partition patch can own annotations that the workload manager omits
// from server-side apply. Clear them after the template commits. The returned
// resource version protects any subsequent handoff.
func (m *Manager) clearRetiredVoterAnnotations(ctx context.Context, desired, applied *appsv1.StatefulSet) error {
	if desired.Annotations[constants.AnnotationVoterTemplateVersion] == "" {
		return nil
	}
	var before *appsv1.StatefulSet
	for _, key := range []string{constants.AnnotationVoterDigestSource, constants.AnnotationVoterHandoffGeneration} {
		if _, ok := applied.Annotations[key]; ok && desired.Annotations[key] == "" {
			if before == nil {
				before = applied.DeepCopy()
			}
			delete(applied.Annotations, key)
		}
	}
	if before == nil {
		return nil
	}
	if err := resourceapply.PatchVoterRollout(ctx, m.client, before, applied); err != nil {
		return fmt.Errorf("clear retired voter annotations: %w", err)
	}
	return nil
}
