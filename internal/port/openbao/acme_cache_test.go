package openbao

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRequiresSharedACMECache(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name                       string
		requested, accepted, ready int32
		want                       bool
	}{
		{"single replica", 1, 0, 1, false},
		{"multi replica", 3, 0, 3, true},
		{"single voter rolling upgrade", 1, 1, 1, false},
		{"requested scale up while a single voter is upgrading", 3, 1, 1, true},
		{"later reduction cannot shrink the accepted upgrade", 1, 3, 1, true},
		{"ready voters still serving during scale down", 1, 0, 3, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Replicas = tt.requested
			cluster.Spec.TLS = openbaov1alpha1.TLSConfig{
				Enabled: true,
				Mode:    openbaov1alpha1.TLSModeACME,
				ACME:    &openbaov1alpha1.ACMEConfig{DirectoryURL: "https://acme.example/directory"},
			}
			cluster.Status.ReadyReplicas = tt.ready
			if tt.accepted > 0 {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
					ExecutionID: "active",
					Inputs:      &openbaov1alpha1.RollingUpgradeInputs{Replicas: tt.accepted},
				}
			}
			if got := RequiresSharedACMECache(cluster); got != tt.want {
				t.Fatalf("RequiresSharedACMECache()=%v, want %v", got, tt.want)
			}
			cluster.Spec.TLS.Mode = openbaov1alpha1.TLSModeOperatorManaged
			if RequiresSharedACMECache(cluster) {
				t.Fatal("operator-managed TLS must not require an ACME cache")
			}
		})
	}
}

func TestACMESharedCacheClaimNameAndPath(t *testing.T) {
	t.Parallel()

	managed := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
				Mode:    openbaov1alpha1.TLSModeACME,
				ACME: &openbaov1alpha1.ACMEConfig{
					DirectoryURL: "https://acme.example/directory",
					SharedCache: &openbaov1alpha1.ACMESharedCacheConfig{
						Mode: openbaov1alpha1.ACMESharedCacheModeManagedPVC,
						Size: "1Gi",
					},
				},
			},
		},
	}
	if got := ACMESharedCacheClaimName(managed); got != "example-acme-cache" {
		t.Fatalf("ACMESharedCacheClaimName(managed)=%q, want %q", got, "example-acme-cache")
	}
	if got := ACMESharedCachePath(managed); got != "/bao/acme-cache/certmagic" {
		t.Fatalf("ACMESharedCachePath(managed)=%q, want %q", got, "/bao/acme-cache/certmagic")
	}

	existing := managed.DeepCopy()
	existing.Spec.TLS.ACME.SharedCache = &openbaov1alpha1.ACMESharedCacheConfig{
		Mode:              openbaov1alpha1.ACMESharedCacheModeExistingPVC,
		ExistingClaimName: "shared-cache",
	}
	if got := ACMESharedCacheClaimName(existing); got != "shared-cache" {
		t.Fatalf("ACMESharedCacheClaimName(existing)=%q, want %q", got, "shared-cache")
	}

	noCache := managed.DeepCopy()
	noCache.Spec.TLS.ACME.SharedCache = nil
	if got := ACMESharedCacheClaimName(noCache); got != "" {
		t.Fatalf("ACMESharedCacheClaimName(noCache)=%q, want empty", got)
	}
	if got := ACMESharedCachePath(noCache); got != "/bao/data/certmagic" {
		t.Fatalf("ACMESharedCachePath(noCache)=%q, want %q", got, "/bao/data/certmagic")
	}
}

func TestUsesManagedAndExistingACMESharedCache(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
				Mode:    openbaov1alpha1.TLSModeACME,
				ACME: &openbaov1alpha1.ACMEConfig{
					DirectoryURL: "https://acme.example/directory",
					SharedCache: &openbaov1alpha1.ACMESharedCacheConfig{
						Mode: openbaov1alpha1.ACMESharedCacheModeManagedPVC,
						Size: "1Gi",
					},
				},
			},
			Unseal: &openbaov1alpha1.UnsealConfig{CredentialsSecretRef: &corev1.LocalObjectReference{Name: "seal-creds"}},
		},
	}
	if !UsesManagedACMESharedCache(cluster) {
		t.Fatal("expected managed ACME shared cache to be detected")
	}

	cluster.Spec.TLS.ACME.SharedCache = &openbaov1alpha1.ACMESharedCacheConfig{
		Mode:              openbaov1alpha1.ACMESharedCacheModeExistingPVC,
		ExistingClaimName: "shared-cache",
	}
	if !UsesExistingACMESharedCache(cluster) {
		t.Fatal("expected existing ACME shared cache to be detected")
	}
}
