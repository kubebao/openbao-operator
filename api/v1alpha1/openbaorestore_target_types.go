package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RestoreTargetLifecycle determines whether a fresh target is retained or deleted.
type RestoreTargetLifecycle string

const (
	RestoreTargetLifecycleRetain     RestoreTargetLifecycle = "Retain"
	RestoreTargetLifecycleDisposable RestoreTargetLifecycle = "Disposable"
)

// RestoreTargetCleanup describes deletion of a disposable target's resources.
type RestoreTargetCleanup string

const (
	RestoreTargetCleanupPending  RestoreTargetCleanup = "Pending"
	RestoreTargetCleanupComplete RestoreTargetCleanup = "Complete"
	RestoreTargetCleanupFailed   RestoreTargetCleanup = "Failed"
)

// RestoreAdministratorDisposition records the administrator's recovery decision.
type RestoreAdministratorDisposition string

const (
	RestoreAdministratorResume  RestoreAdministratorDisposition = "Resume"
	RestoreAdministratorAbandon RestoreAdministratorDisposition = "Abandon"
)

// RestoreAuditFileStorage binds the destination claim and the file devices
// that OpenBao must keep active after it applies the snapshot.
type RestoreAuditFileStorage struct {
	// Mode must be ExistingPVC. Disposable cleanup leaves the claim in place.
	// +kubebuilder:validation:Enum=ExistingPVC
	Mode AuditFileStorageMode `json:"mode"`
	// ExistingClaimName names a separate ReadWriteMany claim in the recovery namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	ExistingClaimName string `json:"existingClaimName"`
	// MountPath must match the source mount under /openbao/audit.
	// +kubebuilder:default=/openbao/audit
	// +kubebuilder:validation:Pattern=`^/openbao/audit(/[^/]+)*$`
	// +optional
	MountPath string `json:"mountPath,omitempty"`
	// Devices lists the declarative file devices to keep active after unseal.
	// A mount alone does not preserve a declarative audit device.
	// +kubebuilder:validation:MinItems=1
	Devices []RestoreFileAuditDevice `json:"devices"`
}

// RestoreFileAuditDevice preserves a declarative file audit device during recovery.
// Copy the path and file options from the source cluster.
type RestoreFileAuditDevice struct {
	// Type must be file. Restore targets cannot configure remote audit sinks.
	// +kubebuilder:validation:Enum=file
	Type string `json:"type"`
	// Path identifies the device in the root namespace.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
	// Description is the optional source device description.
	// +optional
	Description string `json:"description,omitempty"`
	// FileOptions must point to a file within the destination audit mount.
	FileOptions FileAuditOptions `json:"fileOptions"`
}

// RestoreClusterTemplate is the supported fresh recovery target profile.
// Administrators must prepare the destination namespace network boundary.
// +kubebuilder:validation:XValidation:rule="self.tls.enabled && self.tls.mode in ['OperatorManaged', 'External'] && !has(self.tls.acme)",message="restore targets require OperatorManaged or External TLS"
// +kubebuilder:validation:XValidation:rule="self.unseal.type != 'static' || (has(self.unseal.credentialsSecretRef) && size(self.unseal.credentialsSecretRef.name) > 0)",message="static restore targets require the snapshot's static key in credentialsSecretRef"
// +kubebuilder:validation:XValidation:rule="!has(self.unseal.transit) || (has(self.unseal.credentialsSecretRef) && size(self.unseal.credentialsSecretRef.name) > 0 && (!has(self.unseal.transit.token) || size(self.unseal.transit.token) == 0) && (!has(self.unseal.transit.tlsSkipVerify) || !self.unseal.transit.tlsSkipVerify))",message="Transit restore targets require credential references and TLS verification"
// +kubebuilder:validation:XValidation:rule="self.unseal.type in ['static', 'transit', 'kmip', 'kms'] || (has(self.plugins) && self.plugins.exists(p, p.type == 'kms' && p.name == self.unseal.type))",message="OpenBao 2.7 restore targets require a matching KMS plugin for external seal providers"
// +kubebuilder:validation:XValidation:rule="!has(self.plugins) || self.plugins.all(p, p.type == 'kms')",message="restore target plugins are limited to KMS seal plugins"
// +kubebuilder:validation:XValidation:rule="!has(self.initContainer) || self.initContainer.enabled",message="restore targets require the configuration init container"
// +kubebuilder:validation:XValidation:rule="!has(self.version) || !self.version.contains('+') || (has(self.image) && size(self.image.trim()) > 0)",message="restore versions with build metadata require an explicit matching image"
type RestoreClusterTemplate struct {
	// Version accepts stable OpenBao releases from 2.7.0 onward and must match
	// the snapshot source version. Scheduled restore tests can omit this field
	// to use the version recorded with each backup. Restore requests require it.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^((2\.([7-9]|[1-9][0-9]+))|(([3-9]|[1-9][0-9]+)\.(0|[1-9][0-9]*)))\.(0|[1-9][0-9]*)(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`
	Version string `json:"version,omitempty"`

	// Image defaults to the version-derived image. Versions with build metadata
	// require an explicit matching image because '+' is not valid in an image tag.
	// +optional
	Image   string        `json:"image,omitempty"`
	Storage StorageConfig `json:"storage"`
	TLS     TLSConfig     `json:"tls"`

	// AuditFileStorage mounts a pre-created ReadWriteMany claim for file audit
	// devices in the snapshot. Use a separate claim in the destination namespace.
	// Disposable cleanup leaves this claim and its audit records in place.
	// +optional
	AuditFileStorage *RestoreAuditFileStorage `json:"auditFileStorage,omitempty"`

	// Service configures an optional ClusterIP Service for the destination.
	// When omitted, the target has only its internal headless Service.
	// +optional
	Service *RestoreTargetServiceConfig `json:"service,omitempty"`

	// Unseal uses the same provider configuration as OpenBaoCluster. The target
	// must be able to decrypt the snapshot with the original seal key material.
	Unseal UnsealConfig `json:"unseal"`

	// ServiceAccount configures credentials supplied through workload identity.
	// +optional
	ServiceAccount *ServiceAccountConfig `json:"serviceAccount,omitempty"`

	// PodMetadata supplies provider-specific workload identity metadata.
	// +optional
	PodMetadata *PodMetadataConfig `json:"podMetadata,omitempty"`

	// Plugins declares KMS seal plugins required by Unseal. OpenBao 2.7 requires
	// plugins for AWS, Azure, GCP, OCI, and PKCS#11 seals.
	// +optional
	Plugins []Plugin `json:"plugins,omitempty"`

	// Configuration configures KMS plugin behavior for the target server.
	// +optional
	Configuration *RestoreTargetConfiguration `json:"configuration,omitempty"`

	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Probes configures health probes for the restored OpenBao container.
	// +optional
	Probes *ProbeConfig `json:"probes,omitempty"`

	// +optional
	InitContainer *InitContainerConfig `json:"initContainer,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=2
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// RestoreTargetServiceConfig selects destination client Service IP families.
// These settings do not change Pod IP allocation or the internal peer Service.
// +kubebuilder:validation:XValidation:rule="!has(self.ipFamilies) || size(self.ipFamilies) != 2 || self.ipFamilies[0] != self.ipFamilies[1]",message="ipFamilies must not contain duplicate families"
// +kubebuilder:validation:XValidation:rule="!has(self.ipFamilies) || size(self.ipFamilies) != 2 || (has(self.ipFamilyPolicy) && self.ipFamilyPolicy != 'SingleStack')",message="Two IP families require PreferDualStack or RequireDualStack"
type RestoreTargetServiceConfig struct {
	// IPFamilyPolicy selects single-stack or dual-stack Service allocation.
	// When omitted, Kubernetes uses its default Service policy.
	// Two IP families require PreferDualStack or RequireDualStack.
	// +kubebuilder:validation:Enum=SingleStack;PreferDualStack;RequireDualStack
	// +optional
	IPFamilyPolicy *corev1.IPFamilyPolicy `json:"ipFamilyPolicy,omitempty"`

	// IPFamilies selects the Service IP families in primary-first order.
	// The primary family cannot change after the Service is created.
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Enum=IPv4;IPv6
	// +listType=atomic
	// +optional
	IPFamilies []corev1.IPFamily `json:"ipFamilies,omitempty"`
}

// RestoreTargetConfiguration exposes server settings needed by KMS seal plugins.
type RestoreTargetConfiguration struct {
	// Plugin controls downloads, registration, and file ownership for Plugins.
	// Set autoDownload to true to download declared OCI plugins on startup.
	// +optional
	Plugin *PluginConfig `json:"plugin,omitempty"`
}

// RestoreTargetStatus records the single creation attempt and original identities.
// Cleanup reports Kubernetes object deletion, never physical process fencing.
type RestoreTargetStatus struct {
	// ReservedAt records the single target creation attempt.
	ReservedAt metav1.Time `json:"reservedAt"`

	// UID identifies the target OpenBaoCluster created for this request.
	// +optional
	UID types.UID `json:"uid,omitempty"`

	// DataPVCUID identifies the target's original data PersistentVolumeClaim.
	// +optional
	DataPVCUID types.UID `json:"dataPVCUID,omitempty"`

	// AuditPVCUID identifies the existing audit claim observed before target creation.
	// +optional
	AuditPVCUID types.UID `json:"auditPVCUID,omitempty"`

	// BootstrapClusterID is the native cluster ID of the empty target before restore.
	// +optional
	BootstrapClusterID string `json:"bootstrapClusterID,omitempty"`

	// AppliedAt records when the target reported the expected source identity.
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`

	// Cleanup is Pending, Complete, or Failed. A failed ownership check preserves
	// the refused resource; cleanup can still delete the original bound cluster.
	// +kubebuilder:validation:Enum=Pending;Complete;Failed
	// +optional
	Cleanup RestoreTargetCleanup `json:"cleanup,omitempty"`
}
