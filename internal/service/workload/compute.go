package workload

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ErrStatefulSetPrerequisitesMissing signals a missing TLS Secret or shared PVC.
var ErrStatefulSetPrerequisitesMissing = errors.New("StatefulSet prerequisites missing")

// ErrAuditFileStorageStatefulSetRequiresRecreate indicates that the existing StatefulSet
// needs an audit storage pod-template change that is blocked by immutable or admission-locked fields.
var ErrAuditFileStorageStatefulSetRequiresRecreate = errors.New("audit file storage requires StatefulSet recreation")

// ErrAzureWorkloadIdentityStatefulSetRequiresRecreate indicates that adding or removing the
// Azure Key Vault workload identity needs a token volume change that is blocked by
// admission-locked pod-template fields of the existing StatefulSet.
var ErrAzureWorkloadIdentityStatefulSetRequiresRecreate = errors.New("azure workload identity requires StatefulSet recreation")

// Check external inputs before staging a new source. The configuration write
// itself confirms the ConfigMap exists without a second, possibly cached read.
func (m *Manager) checkStatefulSetPrerequisites(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	// Check for TLS secret if TLS is enabled and not in ACME mode
	// In ACME mode, OpenBao manages certificates internally, so no secret is needed
	if cluster.Spec.TLS.Enabled && !portopenbao.UsesACMEMode(cluster) {
		tlsSecretName := resourceidentity.TLSServerSecretName(cluster)
		tlsSecret := &corev1.Secret{}
		if err := m.client.Get(ctx, types.NamespacedName{
			Namespace: cluster.Namespace,
			Name:      tlsSecretName,
		}, tlsSecret); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("%w: TLS server Secret %s/%s not found; cannot create StatefulSet (waiting for TLS reconciliation or external provider)", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, tlsSecretName)
			}
			return fmt.Errorf("failed to get TLS server Secret %s/%s: %w", cluster.Namespace, tlsSecretName, err)
		}
	}

	if claimName := portopenbao.ACMESharedCacheClaimName(cluster); claimName != "" {
		cachePVC := &corev1.PersistentVolumeClaim{}
		if err := m.client.Get(ctx, types.NamespacedName{
			Namespace: cluster.Namespace,
			Name:      claimName,
		}, cachePVC); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("%w: ACME shared cache PVC %s/%s not found; cannot create StatefulSet", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, claimName)
			}
			return fmt.Errorf("failed to get ACME shared cache PVC %s/%s: %w", cluster.Namespace, claimName, err)
		}
	}

	if claimName := portopenbao.AuditFileStorageClaimName(cluster); claimName != "" {
		auditPVC := &corev1.PersistentVolumeClaim{}
		if err := m.client.Get(ctx, types.NamespacedName{
			Namespace: cluster.Namespace,
			Name:      claimName,
		}, auditPVC); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("%w: audit file storage PVC %s/%s not found; cannot create StatefulSet", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, claimName)
			}
			return fmt.Errorf("failed to get audit file storage PVC %s/%s: %w", cluster.Namespace, claimName, err)
		}
	}

	return nil
}

// EnsureStatefulSetWithRevision manages the StatefulSet for the OpenBaoCluster using Server-Side Apply.
// This is exported for use by BlueGreenManager.
// verifiedImageDigest is the verified image digest to use (if provided, overrides cluster.Spec.Image).
// verifiedInitContainerDigest is the resolved init container image to use.
// When operator image verification is enabled, this should be a digest.
// revision is an optional revision identifier for blue/green deployments (e.g., "blue-v1hash" or "green-v2hash").
// disableSelfInit prevents the pod from attempting to initialize itself (used for Green pods that must join).
// If revision is empty, uses the cluster name (backward compatible behavior).
//
// Workload sets the initial strategy and freezes the partition before publication.
func (m *Manager) EnsureStatefulSetWithRevision(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, configContent string, verifiedImageDigest string, verifiedInitContainerDigest string, revision string, disableSelfInit bool) error {
	spec := StatefulSetSpec{
		Name:               resourceidentity.VoterStatefulSetName(cluster, revision),
		Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
		Revision:           revision,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           cluster.Spec.Replicas,
		DisableSelfInit:    disableSelfInit,

		verifyGeneratedUnsealKey: true,
	}
	return m.EnsureStatefulSet(ctx, logger, cluster, configContent, spec)
}

func (m *Manager) EnsureStatefulSet(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, configContent string, spec StatefulSetSpec) error {
	if spec.Pool == "" {
		spec.Pool = constants.LabelValueOpenBaoWorkloadPoolVoter
	}
	existing, err := m.observePool(ctx, logger, cluster, &spec, configContent)
	if err != nil {
		return err
	}
	desired, err := buildStatefulSetForSpec(cluster, configContent, cluster.Status.Initialized, spec, m.platform)
	if err != nil {
		return fmt.Errorf("failed to build StatefulSet for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	if err := preparePool(cluster, spec, existing, desired); err != nil {
		return err
	}

	// Protect existing Pods before staging configuration. The requested count
	// can affect the freeze, but only a separate write can grow the pool.
	requested := *desired.Spec.Replicas
	if err := m.protectPublication(ctx, logger, cluster, spec, existing, desired, configContent); err != nil {
		return err
	}
	recordVoterSource(cluster, spec, existing, desired)
	applied, err := m.publishPool(ctx, cluster, existing, desired, spec, configContent)
	if err != nil {
		return err
	}
	if existing != nil && requested > *existing.Spec.Replicas {
		if err := m.growPool(ctx, cluster, existing, applied, requested); err != nil {
			return err
		}
	}
	if err := m.recordPool(ctx, cluster, spec, applied, configContent); err != nil {
		return fmt.Errorf("verify installed pool %s: %w", applied.Name, err)
	}
	return m.reconcileMaintenanceAnnotationsForPods(ctx, logger, cluster, spec, existing)
}

// Only ordinary Workload reconciliation resolves the serving request.
// Joining Green sets and image repairs cannot confirm publication.
func recordVoterSource(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, existing, desired *appsv1.StatefulSet) {
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolVoter || spec.VoterImageSource == "" ||
		spec.Image != desired.Annotations[constants.AnnotationResolvedMainImage] {
		return
	}
	requested := resourceidentity.OpenBaoSpecImage(cluster)
	if requested != spec.VoterImageSource && requested != spec.Image {
		if existing == nil || spec.VoterImageSource != spec.Image || !readVoterTemplate(existing).retainsSource(cluster, spec.Image) {
			return
		}
	}
	desired.Annotations[constants.AnnotationVoterTemplateSource] = requested
}

func (m *Manager) protectPublication(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec,
	existing, desired *appsv1.StatefulSet, content string,
) error {
	if existing == nil {
		return nil
	}
	err := m.prepareVoterTemplateRollout(ctx, cluster, spec, existing, desired)
	if err == nil {
		return m.reconcileStatefulSetUpdateStrategy(ctx, logger, cluster, spec.Pool, existing)
	}
	if errors.Is(err, portworkload.ErrVoterTemplateRolloutPending) {
		// A withdrawal can restore the original HCL while a retained voter
		// is waiting for its mount. A full partition still uses currentRevision.
		source := existing
		if v := readVoterTemplate(existing); configChanged(existing, content) && v.holdsAllOrdinals() && v.hasDistinctRevisions() &&
			v.withdrawalRequested(cluster, getContainerImage(cluster, spec.Image)) {
			retained, _, readErr := m.voterRestartSource(ctx, existing)
			if readErr != nil {
				return fmt.Errorf("identify retained configuration: %w", readErr)
			}
			source = retained
		}
		if repair := m.restoreMountedConfig(ctx, cluster, source, configMapNameForSpec(cluster, spec), content); repair != nil {
			return repair
		}
	}
	return err
}

func (m *Manager) observePool(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, spec *StatefulSetSpec, content string,
) (*appsv1.StatefulSet, error) {
	key := types.NamespacedName{Namespace: cluster.Namespace, Name: statefulSetNameForSpec(cluster, *spec)}
	sts := &appsv1.StatefulSet{}
	err := m.reader.Get(ctx, key, sts)
	if apierrors.IsNotFound(err) {
		sts = nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to get StatefulSet %s: %w", key, err)
	}

	// A static seal hold also applies when ownership conflicts. Check the
	// original mount before any maintenance or ownership change.
	spec.staticUnsealSecret, err = m.resolveStaticUnsealSource(ctx, logger, cluster, sts, *spec)
	if err != nil {
		return nil, err
	}
	if sts == nil {
		return nil, m.checkPoolRecreation(ctx, cluster, key.Name, *spec, content)
	}
	if err := resourceownership.RequireOwnerProof("manage", sts, cluster); err != nil {
		return nil, err
	}
	if !sts.DeletionTimestamp.IsZero() || sts.ResourceVersion == "" {
		return nil, fmt.Errorf("cannot publish to StatefulSet %s without a current observation", key)
	}
	// A Pod restarted without its workload identity token could not unseal.
	if err := m.GuardAzureWorkloadIdentityStatefulSet(ctx, logger, cluster, sts, *spec); err != nil {
		return nil, err
	}
	// A crash after Create can leave Update ownership. Recover it before
	// asking the API server which fields would survive an apply.
	return sts, resourceapply.PromoteCreateOwnership(ctx, m.client, sts, constants.FieldOwnerOpenBaoOperator)
}

func preparePool(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, existing, desired *appsv1.StatefulSet) error {
	var id string
	if existing != nil {
		if existing.Spec.Replicas == nil || *desired.Spec.Replicas < *existing.Spec.Replicas {
			return fmt.Errorf("cannot reduce StatefulSet %s during template publication", existing.Name)
		}
		id = existing.Annotations[constants.AnnotationBootstrapCreationID]
		if err := preserveAndValidateStatefulSetTemplate(desired, existing); err != nil {
			return err
		}
		if cluster.Status.Initialized || cluster.Status.SelfInitialized {
			removeSelfInitSecretInputs(&desired.Spec.Template.Spec)
		}
	} else if !cluster.Status.Initialized && spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter && !spec.DisableSelfInit {
		id = rand.Text()
	}
	if id != "" {
		desired.Annotations[constants.AnnotationBootstrapCreationID] = id
		desired.Spec.Template.Annotations[constants.AnnotationBootstrapCreationID] = id
	}
	// Resume owns the separate handoff for a held restore target.
	if cluster.Annotations[constants.AnnotationRestoreOrigin] == "" {
		bindConfig(existing, desired, configMapNameForSpec(cluster, spec))
	}
	return nil
}

func preserveLockedStatefulSetTemplateFields(desired *appsv1.StatefulSet, existing *appsv1.StatefulSet) {
	if desired == nil || existing == nil {
		return
	}

	// Pod-level locked fields
	desired.Spec.Template.Spec.Volumes = existing.Spec.Template.Spec.Volumes
	desired.Spec.Template.Spec.AutomountServiceAccountToken = existing.Spec.Template.Spec.AutomountServiceAccountToken
	desired.Spec.Template.Spec.SecurityContext = existing.Spec.Template.Spec.SecurityContext

	// Container locked fields (order-sensitive in admission policy expressions)
	if len(existing.Spec.Template.Spec.Containers) > 0 {
		desiredByName := make(map[string]corev1.Container, len(desired.Spec.Template.Spec.Containers))
		for _, c := range desired.Spec.Template.Spec.Containers {
			desiredByName[c.Name] = c
		}

		newContainers := make([]corev1.Container, 0, len(existing.Spec.Template.Spec.Containers))
		for _, existingC := range existing.Spec.Template.Spec.Containers {
			if desiredC, ok := desiredByName[existingC.Name]; ok {
				desiredC.Command = existingC.Command
				desiredC.Args = existingC.Args
				desiredC.SecurityContext = existingC.SecurityContext
				desiredC.VolumeMounts = existingC.VolumeMounts
				newContainers = append(newContainers, desiredC)
			} else {
				// Do not add/remove containers under a locked policy; keep existing entry.
				newContainers = append(newContainers, existingC)
			}
		}
		desired.Spec.Template.Spec.Containers = newContainers
	}

	// Init container locked fields (order-sensitive in admission policy expressions)
	existingInit := existing.Spec.Template.Spec.InitContainers
	if existingInit != nil {
		desiredByName := make(map[string]corev1.Container, len(desired.Spec.Template.Spec.InitContainers))
		for _, c := range desired.Spec.Template.Spec.InitContainers {
			desiredByName[c.Name] = c
		}

		newInit := make([]corev1.Container, 0, len(existingInit))
		for _, existingC := range existingInit {
			if desiredC, ok := desiredByName[existingC.Name]; ok {
				desiredC.Command = existingC.Command
				desiredC.Args = existingC.Args
				desiredC.VolumeMounts = existingC.VolumeMounts
				desiredC.SecurityContext = existingC.SecurityContext
				newInit = append(newInit, desiredC)
			} else {
				newInit = append(newInit, existingC)
			}
		}
		desired.Spec.Template.Spec.InitContainers = newInit
	}
}

func statefulSetAuditFileStorageRequiresRecreate(desired *appsv1.StatefulSet, existing *appsv1.StatefulSet) bool {
	desiredVolume, ok := statefulSetVolume(desired, auditFileStorageVolumeName)
	if !ok {
		return false
	}
	existingVolume, ok := statefulSetVolume(existing, auditFileStorageVolumeName)
	if !ok || !samePVCVolumeSource(desiredVolume, existingVolume) {
		return true
	}

	desiredMount, ok := statefulSetContainerVolumeMount(desired, constants.ContainerBao, auditFileStorageVolumeName)
	if !ok {
		return false
	}
	existingMount, ok := statefulSetContainerVolumeMount(existing, constants.ContainerBao, auditFileStorageVolumeName)
	if !ok {
		return true
	}
	return existingMount.MountPath != desiredMount.MountPath ||
		existingMount.SubPath != desiredMount.SubPath ||
		existingMount.SubPathExpr != desiredMount.SubPathExpr ||
		existingMount.ReadOnly != desiredMount.ReadOnly
}

// StatefulSetAzureWorkloadIdentityRequiresRecreate reports whether an existing StatefulSet's
// Azure workload identity token volume or mount disagrees with the cluster spec. Both live in
// admission-locked pod-template fields, which the operator preserves from the existing object.
func StatefulSetAzureWorkloadIdentityRequiresRecreate(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) bool {
	if cluster == nil || existing == nil {
		return false
	}
	wantIdentity := azureWorkloadIdentity(cluster.Spec.Unseal) != nil
	existingVolume, hasVolume := statefulSetVolume(existing, constants.VolumeAzureIdentityToken)
	existingMount, hasMount := statefulSetContainerVolumeMount(existing, constants.ContainerBao, constants.VolumeAzureIdentityToken)
	if hasVolume != wantIdentity || hasMount != wantIdentity {
		return true
	}
	if !wantIdentity {
		return false
	}
	desired := azureTokenProjection()
	desiredMount := desired.mount
	return !apiequality.Semantic.DeepEqual(
		defaultedProjectedVolumeSource(existingVolume.VolumeSource),
		defaultedProjectedVolumeSource(desired.volume.VolumeSource),
	) ||
		existingMount.MountPath != desiredMount.MountPath ||
		existingMount.SubPath != desiredMount.SubPath ||
		existingMount.SubPathExpr != desiredMount.SubPathExpr ||
		existingMount.ReadOnly != desiredMount.ReadOnly
}

// defaultedProjectedVolumeSource applies the API server defaults for projected volumes, which
// the rendered volume leaves unset, so a StatefulSet read back from the API server compares
// equal to the one the operator renders.
func defaultedProjectedVolumeSource(source corev1.VolumeSource) corev1.VolumeSource {
	if source.Projected == nil {
		return source
	}
	source = *source.DeepCopy()
	if source.Projected.DefaultMode == nil {
		source.Projected.DefaultMode = ptr.To(corev1.ProjectedVolumeSourceDefaultMode)
	}
	for i := range source.Projected.Sources {
		token := source.Projected.Sources[i].ServiceAccountToken
		if token != nil && token.ExpirationSeconds == nil {
			token.ExpirationSeconds = ptr.To(int64(3600))
		}
	}
	return source
}

// CheckAzureWorkloadIdentityStatefulSet returns ErrAzureWorkloadIdentityStatefulSetRequiresRecreate
// when an existing StatefulSet's token projection disagrees with the cluster spec. Callers must
// check it before they write the seal configuration the StatefulSet's Pods read.
func CheckAzureWorkloadIdentityStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) error {
	if !StatefulSetAzureWorkloadIdentityRequiresRecreate(cluster, existing) {
		return nil
	}
	return fmt.Errorf("%w: StatefulSet %s/%s does not match the requested Azure Key Vault workload identity token projection; recreate the StatefulSet so the locked pod-template fields can be applied", ErrAzureWorkloadIdentityStatefulSetRequiresRecreate, existing.Namespace, existing.Name)
}

func statefulSetVolume(sts *appsv1.StatefulSet, name string) (corev1.Volume, bool) {
	if sts == nil {
		return corev1.Volume{}, false
	}
	return findVolume(sts.Spec.Template.Spec.Volumes, name)
}

func findVolume(volumes []corev1.Volume, name string) (corev1.Volume, bool) {
	for _, volume := range volumes {
		if volume.Name == name {
			return volume, true
		}
	}
	return corev1.Volume{}, false
}

func findVolumeMount(mounts []corev1.VolumeMount, name string) (corev1.VolumeMount, bool) {
	for _, mount := range mounts {
		if mount.Name == name {
			return mount, true
		}
	}
	return corev1.VolumeMount{}, false
}

func samePVCVolumeSource(a corev1.Volume, b corev1.Volume) bool {
	if a.PersistentVolumeClaim == nil || b.PersistentVolumeClaim == nil {
		return a.PersistentVolumeClaim == nil && b.PersistentVolumeClaim == nil
	}
	return a.PersistentVolumeClaim.ClaimName == b.PersistentVolumeClaim.ClaimName &&
		a.PersistentVolumeClaim.ReadOnly == b.PersistentVolumeClaim.ReadOnly
}

func statefulSetContainerVolumeMount(sts *appsv1.StatefulSet, containerName string, volumeName string) (corev1.VolumeMount, bool) {
	if sts == nil {
		return corev1.VolumeMount{}, false
	}
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name != containerName {
			continue
		}
		return findVolumeMount(container.VolumeMounts, volumeName)
	}
	return corev1.VolumeMount{}, false
}
