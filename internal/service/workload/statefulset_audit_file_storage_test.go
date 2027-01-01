package workload

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestStatefulSet_WithAuditFileStorageMount(t *testing.T) {
	cluster := newMinimalCluster("audit-cluster", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC,
		Size: "5Gi",
	}

	statefulSet, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	if err != nil {
		t.Fatalf("buildStatefulSet() error = %v", err)
	}

	volume, ok := getVolume(statefulSet.Spec.Template.Spec.Volumes, auditFileStorageVolumeName)
	if !ok {
		t.Fatal("expected StatefulSet to include audit file storage volume")
	}
	if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != "audit-cluster-audit" {
		t.Fatalf("audit file storage volume = %#v, want PVC audit-cluster-audit", volume)
	}

	mount, ok := getVolumeMount(statefulSet.Spec.Template.Spec.Containers[0].VolumeMounts, auditFileStorageVolumeName)
	if !ok {
		t.Fatal("expected OpenBao container to mount audit file storage volume")
	}
	if got, want := mount.MountPath, portopenbao.AuditFileStorageDefaultMountPath; got != want {
		t.Fatalf("audit file storage mount path = %q, want %q", got, want)
	}
	if got, want := mount.SubPathExpr, portopenbao.AuditFileStoragePodSubPathExpr; got != want {
		t.Fatalf("audit file storage subPathExpr = %q, want %q", got, want)
	}
}

func TestStatefulSet_WithAuditFileStorageCustomMountPath(t *testing.T) {
	cluster := newMinimalCluster("audit-cluster", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode:              openbaov1alpha1.AuditFileStorageModeExistingPVC,
		ExistingClaimName: "audit-rwx",
		MountPath:         "/openbao/audit/collector/../records",
	}

	statefulSet, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	require.NoError(t, err)
	mounts := statefulSet.Spec.Template.Spec.Containers[0].VolumeMounts
	mount, ok := getVolumeMount(mounts, auditFileStorageVolumeName)
	if !ok {
		t.Fatal("expected OpenBao container to mount audit file storage volume")
	}
	if got, want := mount.MountPath, "/openbao/audit/records"; got != want {
		t.Fatalf("audit file storage mount path = %q, want %q", got, want)
	}
	require.Contains(t, statefulSet.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "OPENBAO_OPERATOR_AUDIT_DIR", Value: mount.MountPath})
}

func TestStatefulSet_DoesNotMountAuditFileStorageWithoutResolvedClaim(t *testing.T) {
	cluster := newMinimalCluster("audit-cluster", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode:      openbaov1alpha1.AuditFileStorageModeExistingPVC,
		MountPath: "/openbao/audit/records",
	}

	statefulSet, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	if err != nil {
		t.Fatalf("buildStatefulSet() error = %v", err)
	}

	if _, ok := getVolume(statefulSet.Spec.Template.Spec.Volumes, auditFileStorageVolumeName); ok {
		t.Fatal("did not expect audit file storage volume without a resolved claim name")
	}
	if _, ok := getVolumeMount(statefulSet.Spec.Template.Spec.Containers[0].VolumeMounts, auditFileStorageVolumeName); ok {
		t.Fatal("did not expect audit file storage mount without a resolved claim name")
	}
}

func TestStatefulSetRejectsAuditFileStorageOutsideAuditDirectory(t *testing.T) {
	for _, mode := range []openbaov1alpha1.AuditFileStorageMode{
		openbaov1alpha1.AuditFileStorageModeManagedPVC, openbaov1alpha1.AuditFileStorageModeExistingPVC,
	} {
		t.Run(string(mode), func(t *testing.T) {
			cluster := newMinimalCluster("audit-cluster", "default")
			cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
				Mode: mode, MountPath: "/var/log/openbao/audit",
			}
			if mode == openbaov1alpha1.AuditFileStorageModeManagedPVC {
				cluster.Spec.AuditFileStorage.Size = "5Gi"
			} else {
				cluster.Spec.AuditFileStorage.ExistingClaimName = "audit-rwx"
			}

			statefulSet, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
			require.ErrorContains(t, err, `must be "/openbao/audit" or a subdirectory`)
			require.Nil(t, statefulSet)
		})
	}
}

func TestStatefulSetWithAuditStorageRejectsPKCS11PathOverride(t *testing.T) {
	cluster := newMinimalCluster("audit-cluster", "default")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type:                 portopenbao.SealTypePKCS11,
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "pkcs11-creds"},
		PKCS11: &openbaov1alpha1.PKCS11SealConfig{
			Lib: "/usr/local/lib/libpkcs11.so",
			Runtime: &openbaov1alpha1.PKCS11RuntimeConfig{
				Env: []openbaov1alpha1.PKCS11RuntimeEnvVar{{Name: "PATH", SecretKey: "runtime-path"}},
			},
		},
	}
	_, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	require.NoError(t, err, "leave workloads without audit storage unchanged")

	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC, Size: "5Gi",
	}
	statefulSet, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	require.ErrorContains(t, err, "cannot override PATH")
	require.Nil(t, statefulSet)
}

func TestEnsureStatefulSetRejectsRetainedLegacyAuditMount(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Status.Initialized = true
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC, Size: "5Gi",
	}
	// Represent a StatefulSet written by an older controller without starting a Pod.
	existing, err := buildStatefulSet(cluster, "previous-config", true, "", "", "")
	require.NoError(t, err)
	existing.OwnerReferences = append(existing.OwnerReferences, *workloadOwnershipRef(cluster))
	for i := range existing.Spec.Template.Spec.Containers[0].VolumeMounts {
		mount := &existing.Spec.Template.Spec.Containers[0].VolumeMounts[i]
		if mount.Name == auditFileStorageVolumeName {
			mount.MountPath = "/var/log/openbao/audit"
		}
	}
	cluster.Spec.AuditFileStorage = nil
	mgr := workloadOwnershipManager(cluster, existing)

	err = mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "new-config", StatefulSetSpec{})
	require.ErrorContains(t, err, "cannot reuse audit file storage")
	stored := &appsv1.StatefulSet{}
	require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(existing), stored))
	require.Equal(t, existing.Spec.Template, stored.Spec.Template)
	configMapKey := types.NamespacedName{Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapName(cluster)}
	require.True(t, apierrors.IsNotFound(mgr.client.Get(t.Context(), configMapKey, &corev1.ConfigMap{})))
}

func TestStatefulSetAuditFileStorageRequiresRecreate(t *testing.T) {
	cluster := newMinimalCluster("audit-cluster", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC,
		Size: "5Gi",
	}

	desired, err := buildStatefulSet(cluster, "test-config", true, "", "", "")
	if err != nil {
		t.Fatalf("buildStatefulSet() error = %v", err)
	}
	existing := desired.DeepCopy()
	existing.Spec.Template.Spec.Volumes = removeVolume(existing.Spec.Template.Spec.Volumes, auditFileStorageVolumeName)
	for i := range existing.Spec.Template.Spec.Containers {
		existing.Spec.Template.Spec.Containers[i].VolumeMounts = removeVolumeMount(existing.Spec.Template.Spec.Containers[i].VolumeMounts, auditFileStorageVolumeName)
	}

	if !statefulSetAuditFileStorageRequiresRecreate(desired, existing) {
		t.Fatal("expected missing existing audit file storage volume/mount to require StatefulSet recreation")
	}
	if statefulSetAuditFileStorageRequiresRecreate(desired, desired.DeepCopy()) {
		t.Fatal("did not expect matching audit file storage volume/mount to require StatefulSet recreation")
	}
}

func removeVolume(volumes []corev1.Volume, name string) []corev1.Volume {
	filtered := volumes[:0]
	for _, volume := range volumes {
		if volume.Name != name {
			filtered = append(filtered, volume)
		}
	}
	return filtered
}

func removeVolumeMount(mounts []corev1.VolumeMount, name string) []corev1.VolumeMount {
	filtered := mounts[:0]
	for _, mount := range mounts {
		if mount.Name != name {
			filtered = append(filtered, mount)
		}
	}
	return filtered
}
