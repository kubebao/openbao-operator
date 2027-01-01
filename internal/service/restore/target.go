package restore

import (
	"context"
	"fmt"
	"path"
	"reflect"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const targetBootstrapTimeout = 30 * time.Minute
const targetApplicationTimeout = 10 * time.Minute

func targetApplicationDeadline(request *api.OpenBaoRestore) time.Duration {
	if request.Spec.ClusterTemplate == nil {
		return targetApplicationTimeout
	}
	return targetApplicationTimeout + portworkload.StartupBudgetExtension(request.Spec.ClusterTemplate.Probes)
}

func targetBootstrapDeadline(request *api.OpenBaoRestore) time.Duration {
	return targetBootstrapTimeout + targetApplicationDeadline(request) - targetApplicationTimeout
}

// Initial validation starts with the request. After reservation the new
// cluster has its own startup budget, independent of the source binding wait.
func freshTargetTimeout(request *api.OpenBaoRestore, now time.Time) string {
	if target := request.Status.Target; target != nil {
		if now.After(target.ReservedAt.Add(targetBootstrapDeadline(request))) {
			return "Fresh target bootstrap deadline exceeded"
		}
	} else if request.Status.StartTime != nil && now.After(request.Status.StartTime.Add(targetBootstrapDeadline(request))) {
		return "Fresh target validation deadline exceeded"
	}
	return ""
}

// OpenBao removes declarative devices missing from the target configuration
// after unseal. Preserve their identity and file options as well as the mount.
func projectRestoreAudit(audit *api.RestoreAuditFileStorage) (*api.AuditFileStorageConfig, []api.AuditDevice) {
	if audit == nil {
		return nil, nil
	}
	storage := &api.AuditFileStorageConfig{
		Mode: audit.Mode, ExistingClaimName: audit.ExistingClaimName, MountPath: audit.MountPath,
	}
	devices := make([]api.AuditDevice, 0, len(audit.Devices))
	for _, d := range audit.Devices {
		devices = append(devices, api.AuditDevice{
			Type: d.Type, Path: d.Path, Description: d.Description, FileOptions: &d.FileOptions,
		})
	}
	return storage, devices
}

func projectRestoreTarget(request *api.OpenBaoRestore) *api.OpenBaoCluster {
	template := request.Spec.ClusterTemplate.DeepCopy()
	storage, devices := projectRestoreAudit(template.AuditFileStorage)
	var configuration *api.OpenBaoConfiguration
	if template.Configuration != nil {
		configuration = &api.OpenBaoConfiguration{Plugin: template.Configuration.Plugin}
	}
	var service *api.ServiceConfig
	if template.Service != nil {
		service = &api.ServiceConfig{
			IPFamilyPolicy: template.Service.IPFamilyPolicy,
			IPFamilies:     template.Service.IPFamilies,
		}
	}
	oidc := &api.SelfInitOIDCConfig{Enabled: true}
	if request.Spec.ServiceAccountName != "" {
		oidc.AdditionalSubjects = &api.SelfInitOIDCAdditionalSubjects{
			Restore: []api.KubernetesServiceAccountSubject{
				api.KubernetesServiceAccountSubject("system:serviceaccount:" + request.Namespace + ":" + request.Spec.ServiceAccountName),
			},
		}
	}
	return &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        request.Spec.Cluster,
			Namespace:   request.Namespace,
			Annotations: map[string]string{constants.AnnotationRestoreOrigin: string(request.UID)},
		},
		Spec: api.OpenBaoClusterSpec{
			Version:           template.Version,
			Image:             template.Image,
			Replicas:          1,
			Profile:           api.ProfileDevelopment,
			DeletionPolicy:    api.DeletionPolicyRetain,
			ControllerJWTMode: api.ControllerJWTModeTarget,
			Storage:           template.Storage,
			AuditFileStorage:  storage,
			Audit:             devices,
			TLS:               template.TLS,
			Service:           service,
			Resources:         template.Resources,
			Probes:            template.Probes,
			InitContainer:     template.InitContainer,
			ImagePullSecrets:  template.ImagePullSecrets,
			Unseal:            &template.Unseal,
			ServiceAccount:    template.ServiceAccount,
			PodMetadata:       template.PodMetadata,
			Plugins:           template.Plugins,
			Configuration:     configuration,
			SelfInit: &api.SelfInitConfig{
				Enabled: true,
				OIDC:    oidc,
				Requests: []api.SelfInitRequest{{
					Name:      "restore-bootstrap-check",
					Operation: api.SelfInitOperationRead,
					Path:      "sys/storage/raft/configuration",
				}},
			},
		},
	}
}

// reconcileFreshTarget makes one creation attempt. A lost response can bind the object
// with this request's protected origin; absence never authorizes another create.
func (m *Manager) reconcileFreshTarget(ctx context.Context, logger logr.Logger, request *api.OpenBaoRestore) (bool, ctrl.Result, error) {
	if request.Spec.ClusterTemplate == nil {
		return true, ctrl.Result{}, nil
	}

	cluster := &api.OpenBaoCluster{}
	key := client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}
	err := m.reader.Get(ctx, key, cluster)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, ctrl.Result{}, err
	}

	if request.Status.Target == nil {
		result, createErr := m.createFreshTarget(ctx, logger, request, err == nil)
		return false, result, createErr
	}

	target := request.Status.Target
	if apierrors.IsNotFound(err) || cluster.Annotations[constants.AnnotationRestoreOrigin] != string(request.UID) ||
		(target.UID != "" && cluster.UID != target.UID) || cluster.DeletionTimestamp != nil {
		result, err := m.failRestore(ctx, logger, request, "Reserved target is missing, replaced, or deleting; it will not be recreated", ReasonTargetUnavailable)
		return false, result, err
	}
	if target.UID == "" {
		before := request.DeepCopy()
		target.UID = cluster.UID
		return false, ctrl.Result{RequeueAfter: restoreRequeueImmediately}, m.patchStatus(ctx, request, before)
	}
	if message := freshTargetTimeout(request, time.Now()); message != "" {
		result, err := m.failRestore(ctx, logger, request, message, ReasonTargetBootstrapTimedOut)
		return false, result, err
	}

	if audit := request.Spec.ClusterTemplate.AuditFileStorage; audit != nil {
		claim, err := m.targetAuditClaim(ctx, request)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		storage, devices := projectRestoreAudit(audit)
		if claim == nil || claim.UID != target.AuditPVCUID || !reflect.DeepEqual(cluster.Spec.AuditFileStorage, storage) ||
			!reflect.DeepEqual(cluster.Spec.Audit, devices) {
			result, err := m.failRestore(ctx, logger, request, "Fresh target audit PVC, mount or device changed before restore", ReasonTargetStorageChanged)
			return false, result, err
		}
		if claim.Status.Phase != corev1.ClaimBound {
			return false, ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
		}
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: targetPVCName(request)}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
		}
		return false, ctrl.Result{}, err
	}
	// Destination workloads are trusted: another StatefulSet can copy this owner
	// annotation. The check prevents accidental adoption, not tenant forgery.
	if !originalTargetPVC(pvc, cluster) ||
		(target.DataPVCUID != "" && target.DataPVCUID != pvc.UID) {
		result, err := m.failRestore(ctx, logger, request, "Fresh target PVC was replaced or lacks original owner proof", ReasonTargetStorageChanged)
		return false, result, err
	}
	if target.DataPVCUID == "" {
		before := request.DeepCopy()
		target.DataPVCUID = pvc.UID
		return false, ctrl.Result{RequeueAfter: restoreRequeueImmediately}, m.patchStatus(ctx, request, before)
	}
	if target.BootstrapClusterID != "" {
		return true, ctrl.Result{}, nil
	}

	active, err := m.targetHealth(ctx, cluster)
	if err != nil {
		return false, ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
	}
	health := active.health
	if health.Version != request.Spec.Source.ExpectedVersion || health.ClusterID == "" || health.ClusterID == request.Spec.Source.ExpectedClusterID {
		result, err := m.failRestore(ctx, logger, request, "Fresh target must report the expected version and a distinct native identity", ReasonTargetIdentityMismatch)
		return false, result, err
	}
	before := request.DeepCopy()
	target.BootstrapClusterID = health.ClusterID
	return false, ctrl.Result{RequeueAfter: restoreRequeueImmediately}, m.patchStatus(ctx, request, before)
}

// A pre-created claim can still be waiting for its first consumer. Bind its
// identity before creating the target and require Bound before submission.
func (m *Manager) targetAuditClaim(ctx context.Context, request *api.OpenBaoRestore) (*corev1.PersistentVolumeClaim, error) {
	audit := request.Spec.ClusterTemplate.AuditFileStorage
	if audit.Mode != api.AuditFileStorageModeExistingPVC || audit.ExistingClaimName == "" {
		return nil, nil
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: audit.ExistingClaimName}, claim); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if claim.UID == "" || claim.DeletionTimestamp != nil || claim.Status.Phase == corev1.ClaimLost ||
		!slices.Contains(claim.Spec.AccessModes, corev1.ReadWriteMany) {
		return nil, nil
	}
	return claim, nil
}

func validTargetAudit(cluster *api.OpenBaoCluster) bool {
	mount := portopenbao.AuditFileStorageMountPath(cluster)
	if raw := cluster.Spec.AuditFileStorage.MountPath; raw != "" && raw != mount {
		return false
	}
	if len(cluster.Spec.Audit) == 0 || portopenbao.ValidateAuditFileStorageMountPath(mount) != nil {
		return false
	}
	for _, device := range cluster.Spec.Audit {
		if device.Type != "file" || device.FileOptions == nil {
			return false
		}
		file := device.FileOptions.FilePath
		if file != path.Clean(file) || !portopenbao.PathUnderAuditFileStorage(cluster, file) {
			return false
		}
	}
	return true
}

func (m *Manager) createFreshTarget(ctx context.Context, logger logr.Logger, request *api.OpenBaoRestore, targetExists bool) (ctrl.Result, error) {
	if message := freshTargetTimeout(request, time.Now()); message != "" {
		result, err := m.failRestore(ctx, logger, request, message, ReasonTargetBootstrapTimedOut)
		return result, err
	}
	if targetExists {
		result, err := m.failRestore(ctx, logger, request, "Fresh targets cannot adopt an existing OpenBaoCluster", ReasonTargetCollision)
		return result, err
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: targetPVCName(request)}, pvc); !apierrors.IsNotFound(err) {
		if err != nil {
			return ctrl.Result{}, err
		}
		result, err := m.failRestore(ctx, logger, request, "Fresh target data PVC already exists", ReasonTargetCollision)
		return result, err
	}

	child := projectRestoreTarget(request)
	target := &api.RestoreTargetStatus{}
	if child.Spec.AuditFileStorage != nil {
		if !validTargetAudit(child) {
			return m.failRestore(ctx, logger, request, "Fresh target audit PVC requires file audit devices under the configured /openbao/audit mount", ReasonDestinationRejected)
		}
		claim, err := m.targetAuditClaim(ctx, request)
		if err != nil {
			return ctrl.Result{}, err
		}
		if claim == nil {
			return m.failRestore(ctx, logger, request, "Fresh target requires an existing ReadWriteMany audit PVC", ReasonDestinationRejected)
		}
		target.AuditPVCUID = claim.UID
	}
	// Validate before consuming the creation attempt. This also applies API
	// defaults and installation-specific admission to the bounded template.
	if err := m.client.Create(ctx, child, client.DryRunAll); err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			result, err := m.failRestore(ctx, logger, request, "Fresh target rejected by destination admission", ReasonDestinationRejected)
			return result, err
		}
		return ctrl.Result{}, fmt.Errorf("validate fresh target: %w", err)
	}
	child.ObjectMeta = projectRestoreTarget(request).ObjectMeta
	before := request.DeepCopy()
	target.ReservedAt = metav1.Now()
	request.Status.Target = target
	if err := m.patchStatus(ctx, request, before); err != nil {
		return ctrl.Result{}, err
	}
	if err := m.client.Create(ctx, child); err != nil {
		return ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, fmt.Errorf("fresh target creation attempt: %w", err)
	}
	return ctrl.Result{RequeueAfter: restoreRequeueImmediately}, nil
}

func targetPVCName(request *api.OpenBaoRestore) string {
	return "data-" + request.Spec.Cluster + "-0"
}

// A failed or cancelled retained target remains available for administrator work,
// including failures before an execution record exists.
func (m *Manager) releaseUnsubmittedTarget(ctx context.Context, request *api.OpenBaoRestore) error {
	if request.Spec.TargetLifecycle != api.RestoreTargetLifecycleRetain || request.Status.Target == nil || !restoreSubmissionExcluded(request) {
		return nil
	}

	cluster := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}, cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	if cluster.Annotations[constants.AnnotationRestoreOrigin] != string(request.UID) ||
		(request.Status.Target.UID != "" && request.Status.Target.UID != cluster.UID) {
		return nil
	}

	before := cluster.DeepCopy()
	cluster.Spec.Paused = true
	delete(cluster.Annotations, constants.AnnotationRestoreOrigin)
	return m.client.Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func originalTargetPVC(pvc *corev1.PersistentVolumeClaim, cluster *api.OpenBaoCluster) bool {
	return resourceownership.HasOwnerUIDAnnotation(pvc, cluster) &&
		!pvc.CreationTimestamp.Before(&cluster.CreationTimestamp)
}

// needsTargetCleanup applies to terminal reconciliation and request deletion.
// Unknown requests with started cleanup must also finish their final status write.
func needsTargetCleanup(request *api.OpenBaoRestore) bool {
	return request.Spec.TargetLifecycle == api.RestoreTargetLifecycleDisposable &&
		request.Status.Target != nil && request.Status.Target.Cleanup != api.RestoreTargetCleanupComplete &&
		request.Status.AdministratorDisposition != api.RestoreAdministratorAbandon
}
