package certs

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"testing"
	"time"

	"github.com/go-logr/logr"
	clusterpkg "github.com/kubebao/openbao-operator/internal/adapter/cluster"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestSecretNames(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	tests := []struct {
		name     string
		fn       func(*openbaov1alpha1.OpenBaoCluster) string
		expected string
	}{
		{
			name:     "CA secret name suffix",
			fn:       caSecretName,
			expected: "test-cluster-tls-ca",
		},
		{
			name:     "Server secret name suffix",
			fn:       resourceidentity.TLSServerSecretName,
			expected: "test-cluster-tls-server",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.fn(cluster)
			if got != tt.expected {
				t.Fatalf("got %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestBuildServerSANsIncludesDefaultsAndExtraSANs(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prod-cluster",
			Namespace: "security",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
				ExtraSANs: []string{
					" 10.0.0.10 ",
				},
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
		},
	}

	host := "bao.example.com"
	cluster.Spec.Ingress = &openbaov1alpha1.IngressConfig{
		Enabled: true,
		Host:    host,
	}

	dnsNames, ipAddresses, err := buildServerSANs(cluster, nil)
	if err != nil {
		t.Fatalf("buildServerSANs() error = %v", err)
	}

	expectDNS := map[string]bool{
		"*.prod-cluster.security.svc":        false,
		"prod-cluster.security.svc":          false,
		"*.security.svc":                     false,
		"localhost":                          false,
		"bao.example.com":                    false,
		"openbao-cluster-prod-cluster.local": false,
	}

	for _, name := range dnsNames {
		if _, ok := expectDNS[name]; ok {
			expectDNS[name] = true
		}
	}

	for name, seen := range expectDNS {
		if !seen {
			t.Fatalf("expected DNS SAN %q to be present", name)
		}
	}
	for _, name := range dnsNames {
		if name == "10.0.0.10" || name == " 10.0.0.10 " {
			t.Fatalf("expected IP extraSAN to be classified only as an IP SAN, found DNS SAN %q", name)
		}
	}

	foundIP := false
	for _, ip := range ipAddresses {
		if ip != nil && ip.String() == "10.0.0.10" {
			foundIP = true
			break
		}
	}
	if !foundIP {
		t.Fatalf("expected IP SAN 10.0.0.10 to be present")
	}
}

func TestShouldRotateServerCert(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name           string
		notAfterOffset time.Duration
		rotation       string
		wantRotate     bool
		wantErr        bool
	}{
		{
			name:           "no rotation when far from expiry",
			notAfterOffset: 48 * time.Hour,
			rotation:       "24h",
			wantRotate:     false,
			wantErr:        false,
		},
		{
			name:           "rotate when within window",
			notAfterOffset: 6 * time.Hour,
			rotation:       "24h",
			wantRotate:     true,
			wantErr:        false,
		},
		{
			name:           "error for invalid rotation period",
			notAfterOffset: 24 * time.Hour,
			rotation:       "not-a-duration",
			wantRotate:     false,
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cert := &openbaov1alpha1.OpenBaoCluster{}
			_ = cert

			x509Cert := &x509.Certificate{
				NotAfter: now.Add(tt.notAfterOffset),
			}

			gotRotate, err := shouldRotateServerCert(x509Cert, now, tt.rotation)
			if (err != nil) != tt.wantErr {
				t.Fatalf("shouldRotateServerCert() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && gotRotate != tt.wantRotate {
				t.Fatalf("shouldRotateServerCert() = %v, want %v", gotRotate, tt.wantRotate)
			}
		})
	}
}

func TestReconcileCreatesCAAndServerSecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	manager := NewManagerWithReloader(client, scheme, nil)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dev-cluster",
			Namespace: "security",
			UID:       types.UID("dev-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.1.0",
			Image:    "openbao/openbao:2.1.0",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	_, err := manager.Reconcile(context.Background(), logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	caSecret := &corev1.Secret{}
	err = client.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, caSecret)
	if err != nil {
		t.Fatalf("expected CA Secret to exist: %v", err)
	}

	if len(caSecret.Data[caCertKey]) == 0 {
		t.Fatalf("expected CA Secret to contain %q", caCertKey)
	}
	if len(caSecret.Data[caKeyKey]) == 0 {
		t.Fatalf("expected CA Secret to contain %q", caKeyKey)
	}
	if caSecret.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator {
		t.Fatalf("expected CA Secret to include managed-by label")
	}
	if caSecret.Labels[constants.LabelOpenBaoCluster] != cluster.Name {
		t.Fatalf("expected CA Secret to include cluster label %q", cluster.Name)
	}

	serverSecret := &corev1.Secret{}
	err = client.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, serverSecret)
	if err != nil {
		t.Fatalf("expected server TLS Secret to exist: %v", err)
	}

	if len(serverSecret.Data[tlsCertKey]) == 0 {
		t.Fatalf("expected server TLS Secret to contain %q", tlsCertKey)
	}
	if len(serverSecret.Data[tlsKeyKey]) == 0 {
		t.Fatalf("expected server TLS Secret to contain %q", tlsKeyKey)
	}
	if len(serverSecret.Data[caCertKey]) == 0 {
		t.Fatalf("expected server TLS Secret to contain %q", caCertKey)
	}
	if serverSecret.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator {
		t.Fatalf("expected server TLS Secret to include managed-by label")
	}
	if serverSecret.Labels[constants.LabelOpenBaoCluster] != cluster.Name {
		t.Fatalf("expected server TLS Secret to include cluster label %q", cluster.Name)
	}
}

func TestReconcileBackfillsManagedSecretLabels(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backfill-cluster",
			Namespace: "security",
			UID:       types.UID("backfill-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	now := time.Now()
	caCertPEM, caKeyPEM, err := generateCA(cluster, now)
	if err != nil {
		t.Fatalf("failed to generate CA: %v", err)
	}
	caCert, caKey, _, err := parseCAFromSecret(&corev1.Secret{Data: map[string][]byte{
		caCertKey: caCertPEM,
		caKeyKey:  caKeyPEM,
	}})
	if err != nil {
		t.Fatalf("failed to parse generated CA: %v", err)
	}
	serverCertPEM, serverKeyPEM, err := issueServerCertificate(cluster, caCert, caKey, now, nil)
	if err != nil {
		t.Fatalf("failed to issue server cert: %v", err)
	}

	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      caSecretName(cluster),
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				constants.AnnotationOpenBaoOwnerUID: string(cluster.UID),
			},
			Labels: map[string]string{
				constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
			},
			OwnerReferences: []metav1.OwnerReference{certOwnerRef(cluster)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			caCertKey: caCertPEM,
			caKeyKey:  caKeyPEM,
		},
	}
	serverSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceidentity.TLSServerSecretName(cluster),
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				constants.AnnotationOpenBaoOwnerUID: string(cluster.UID),
			},
			Labels: map[string]string{
				constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
			},
			OwnerReferences: []metav1.OwnerReference{certOwnerRef(cluster)},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			tlsCertKey: serverCertPEM,
			tlsKeyKey:  serverKeyPEM,
			caCertKey:  caCertPEM,
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, serverSecret).Build()
	manager := NewManagerWithReloader(client, scheme, nil)

	if _, err := manager.Reconcile(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	gotCA := &corev1.Secret{}
	if err := client.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, gotCA); err != nil {
		t.Fatalf("failed to get CA Secret: %v", err)
	}
	if gotCA.Labels[constants.LabelOpenBaoCluster] != cluster.Name {
		t.Fatalf("expected CA Secret to include cluster label %q", cluster.Name)
	}

	gotServer := &corev1.Secret{}
	if err := client.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, gotServer); err != nil {
		t.Fatalf("failed to get server Secret: %v", err)
	}
	if gotServer.Labels[constants.LabelOpenBaoCluster] != cluster.Name {
		t.Fatalf("expected server Secret to include cluster label %q", cluster.Name)
	}
}

func TestReconcileRejectsIncompleteOperatorManagedSecretOwnerProof(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "preseeded-cluster",
			Namespace: "security",
			UID:       types.UID("preseeded-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{Size: "10Gi"},
		},
	}
	seedClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	manager := NewManagerWithReloader(seedClient, scheme, nil)
	_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)

	for _, tt := range []struct {
		name       string
		secretName string
		remove     func(*corev1.Secret)
	}{
		{name: "CA with controller reference only", secretName: caSecretName(cluster), remove: func(s *corev1.Secret) {
			s.Annotations = nil
		}},
		{name: "server with controller reference only", secretName: resourceidentity.TLSServerSecretName(cluster), remove: func(s *corev1.Secret) {
			s.Annotations = nil
		}},
		{name: "server with annotation only", secretName: resourceidentity.TLSServerSecretName(cluster), remove: func(s *corev1.Secret) {
			s.OwnerReferences = nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			caSecret, serverSecret := &corev1.Secret{}, &corev1.Secret{}
			caKey := ctrlclient.ObjectKey{Namespace: cluster.Namespace, Name: caSecretName(cluster)}
			serverKey := ctrlclient.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.TLSServerSecretName(cluster)}
			require.NoError(t, seedClient.Get(t.Context(), caKey, caSecret))
			require.NoError(t, seedClient.Get(t.Context(), serverKey, serverSecret))
			observed := caSecret
			if tt.secretName == serverSecret.Name {
				observed = serverSecret
			}
			tt.remove(observed)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, caSecret, serverSecret).Build()
			_, err := NewManagerWithReloader(c, scheme, nil).Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorContains(t, err, "requires managed controller owner")

			stored := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), ctrlclient.ObjectKeyFromObject(observed), stored))
			require.Equal(t, observed.ResourceVersion, stored.ResourceVersion)
		})
	}
}

func TestWriteOwnedSecretDoesNotReplaceNewlyCreatedSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "race-cluster",
			Namespace: "security",
			UID:       types.UID("race-cluster-uid"),
		},
	}
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      caSecretName(cluster),
			Namespace: cluster.Namespace,
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	manager := NewManagerWithReloader(client, scheme, nil)

	desired := buildCASecret(cluster, caSecretName(cluster), []byte("ca"), []byte("key"))
	err := manager.writeOwnedSecret(t.Context(), cluster, desired, nil, "CA Secret")
	require.True(t, apierrors.IsAlreadyExists(err), "expected create conflict, got %v", err)
}

func TestWriteOwnedSecretRequiresObservedVersionForRotation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "rotation", Namespace: "security", UID: "cluster-uid",
	}}
	existing := buildServerSecret(cluster, resourceidentity.TLSServerSecretName(cluster), []byte("old cert"), []byte("old key"), []byte("ca"))
	existing.UID = "secret-uid"
	existing.OwnerReferences = []metav1.OwnerReference{certOwnerRef(cluster)}
	existing.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}

	for _, tt := range []struct {
		name   string
		change func(context.Context, ctrlclient.Client, *corev1.Secret) error
		isErr  func(error) bool
	}{
		{name: "changed after observation", change: func(ctx context.Context, c ctrlclient.Client, secret *corev1.Secret) error {
			secret.Annotations["test.openbao.org/updated"] = "true"
			return c.Update(ctx, secret)
		}, isErr: apierrors.IsConflict},
		{name: "deleted after observation", change: func(ctx context.Context, c ctrlclient.Client, secret *corev1.Secret) error {
			return c.Delete(ctx, secret)
		}, isErr: apierrors.IsNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing.DeepCopy()).Build()
			observed := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), ctrlclient.ObjectKeyFromObject(existing), observed))
			require.NoError(t, tt.change(t.Context(), c, observed.DeepCopy()))
			desired := buildServerSecret(cluster, existing.Name, []byte("new cert"), []byte("new key"), []byte("ca"))
			manager := NewManagerWithReloader(c, scheme, nil)
			err := manager.writeOwnedSecret(t.Context(), cluster, desired, observed, "server TLS Secret")
			require.True(t, tt.isErr(err), "expected a rejected rotation, got %v", err)
		})
	}
}

type recordingReloadSignaler struct {
	called   bool
	lastHash string
}

func certOwnerRef(cluster *openbaov1alpha1.OpenBaoCluster) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: openbaov1alpha1.GroupVersion.String(),
		Kind:       "OpenBaoCluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
		Controller: &controller,
	}
}

func (r *recordingReloadSignaler) SignalReload(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, certHash string) error {
	r.called = true
	r.lastHash = certHash
	return nil
}

func TestSignalReloadIfNeededUsesVersionedReloadPath(t *testing.T) {
	tests := []struct {
		name       string
		version    string
		wantSignal bool
	}{
		{name: "wrapper before 2.7", version: "2.6.3", wantSignal: true},
		{name: "native from 2.7", version: "2.7.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reloader := &recordingReloadSignaler{}
			manager := &Manager{reloader: reloader}
			cluster := &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Version: tt.version, TLS: openbaov1alpha1.TLSConfig{Enabled: true},
			}}
			if err := manager.signalReloadIfNeeded(context.Background(), logr.Discard(), cluster, []byte("cert")); err != nil {
				t.Fatalf("signalReloadIfNeeded() error = %v", err)
			}
			if reloader.called != tt.wantSignal {
				t.Fatalf("reloader called = %t, want %t", reloader.called, tt.wantSignal)
			}
		})
	}
}

func TestReconcileTriggersReloadOnNewServerCert(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	reloader := &recordingReloadSignaler{}
	manager := NewManagerWithReloader(client, scheme, reloader)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "reload-cluster",
			Namespace: "security",
			UID:       types.UID("reload-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.1.0",
			Image:    "openbao/openbao:2.1.0",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	_, err := manager.Reconcile(context.Background(), logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if !reloader.called {
		t.Fatalf("expected reload signaler to be called on initial server certificate creation")
	}
	if reloader.lastHash == "" {
		t.Fatalf("expected non-empty certificate hash from reload signaler")
	}
}

func TestReconcileRotatesNearExpiryCertAndSignalsReload(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	reloader := &recordingReloadSignaler{}
	manager := NewManagerWithReloader(client, scheme, reloader)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rotate-cluster",
			Namespace: "security",
			UID:       types.UID("rotate-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "24h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	ctx := context.Background()

	// First reconcile bootstraps CA and server certificate and triggers a reload.
	if _, err := manager.Reconcile(ctx, logr.Discard(), cluster); err != nil {
		t.Fatalf("initial Reconcile() error = %v", err)
	}
	if !reloader.called || reloader.lastHash == "" {
		t.Fatalf("expected initial reload signaler call with non-empty hash")
	}

	initialHash := reloader.lastHash
	reloader.called = false
	reloader.lastHash = ""

	// Fetch CA and server Secrets so we can replace the server certificate with one
	// that is near expiry and should trigger rotation.
	caSecret := &corev1.Secret{}
	if err := client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, caSecret); err != nil {
		t.Fatalf("expected CA Secret to exist: %v", err)
	}

	serverSecret := &corev1.Secret{}
	if err := client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, serverSecret); err != nil {
		t.Fatalf("expected server Secret to exist: %v", err)
	}

	caCert, caKey, _, err := parseCAFromSecret(caSecret)
	if err != nil {
		t.Fatalf("parseCAFromSecret() error = %v", err)
	}

	// Issue a new server certificate that expires soon, so that the configured
	// rotation period ("24h") will consider it within the rotation window.
	now := time.Now()
	serial, err := randSerialNumber()
	if err != nil {
		t.Fatalf("randSerialNumber() error = %v", err)
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "rotate-cluster.openbao.svc",
			Organization: []string{"OpenBao Operator"},
		},
		NotBefore: now.Add(-1 * time.Hour),
		NotAfter:  now.Add(6 * time.Hour),
		KeyUsage:  x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
			x509.ExtKeyUsageClientAuth,
		},
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate server key: %v", err)
	}

	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &privKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("failed to create near-expiry server certificate: %v", err)
	}

	serverCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	serverSecret.Data[tlsCertKey] = serverCertPEM
	if err := client.Update(ctx, serverSecret); err != nil {
		t.Fatalf("failed to update server Secret with near-expiry cert: %v", err)
	}

	// Second reconcile should detect that the certificate is within the rotation
	// window, rotate it, and signal reload with a new hash.
	if _, err := manager.Reconcile(ctx, logr.Discard(), cluster); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	if !reloader.called {
		t.Fatalf("expected reload signaler to be called after rotation")
	}
	if reloader.lastHash == "" {
		t.Fatalf("expected non-empty certificate hash after rotation")
	}
	if reloader.lastHash == initialHash {
		t.Fatalf("expected certificate hash to change after rotation")
	}
}

func TestReconcileReissuesServerCertOnSANMismatch(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "san-mismatch-cluster",
			Namespace: "security",
			UID:       types.UID("san-mismatch-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				RotationPeriod: "720h",
			},
			Ingress: &openbaov1alpha1.IngressConfig{
				Enabled: true,
				Host:    "bao.example.com",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	staleCluster := cluster.DeepCopy()
	staleCluster.Spec.Ingress = nil

	now := time.Now()
	caCertPEM, caKeyPEM, err := generateCA(cluster, now)
	if err != nil {
		t.Fatalf("generateCA() error = %v", err)
	}
	caCert, caKey, parsedCAPEM, err := parseCAFromSecret(&corev1.Secret{
		Data: map[string][]byte{
			caCertKey: caCertPEM,
			caKeyKey:  caKeyPEM,
		},
	})
	if err != nil {
		t.Fatalf("parseCAFromSecret() error = %v", err)
	}

	staleDNSSANs := clusterpkg.ComputeRequiredDNSSANs(staleCluster)
	staleServerCertPEM, staleServerKeyPEM, err := issueServerCertificate(staleCluster, caCert, caKey, now, staleDNSSANs)
	if err != nil {
		t.Fatalf("issueServerCertificate() error = %v", err)
	}

	caSecret := buildCASecret(cluster, caSecretName(cluster), caCertPEM, caKeyPEM)
	serverSecret := buildServerSecret(cluster, resourceidentity.TLSServerSecretName(cluster), staleServerCertPEM, staleServerKeyPEM, parsedCAPEM)
	for _, secret := range []*corev1.Secret{caSecret, serverSecret} {
		secret.OwnerReferences = []metav1.OwnerReference{certOwnerRef(cluster)}
		secret.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, serverSecret).Build()
	reloader := &recordingReloadSignaler{}
	manager := NewManagerWithReloader(client, scheme, reloader)

	if _, err := manager.Reconcile(context.Background(), logr.Discard(), cluster); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if !reloader.called {
		t.Fatalf("expected reload signaler to be called after SAN mismatch reissue")
	}

	updatedServerSecret := &corev1.Secret{}
	if err := client.Get(context.Background(), types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, updatedServerSecret); err != nil {
		t.Fatalf("expected updated server TLS Secret to exist: %v", err)
	}

	if string(updatedServerSecret.Data[tlsCertKey]) == string(staleServerCertPEM) {
		t.Fatalf("expected server TLS Secret certificate to be reissued")
	}

	updatedCert, err := parseServerCertificateFromSecret(updatedServerSecret)
	if err != nil {
		t.Fatalf("parseServerCertificateFromSecret() error = %v", err)
	}
	expectedDNSSANs := clusterpkg.ComputeRequiredDNSSANs(cluster)
	expectedDNS, expectedIPs, err := buildServerSANs(cluster, expectedDNSSANs)
	if err != nil {
		t.Fatalf("buildServerSANs() error = %v", err)
	}
	if !certSANsMatch(updatedCert, expectedDNS, expectedIPs) {
		t.Fatalf("updated certificate SANs do not match expected SANs")
	}
}

func TestReconcileExternalModeWaitsForSecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	manager := NewManagerWithReloader(client, scheme, nil)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-cluster",
			Namespace: "security",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				Mode:           openbaov1alpha1.TLSModeExternal,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	ctx := context.Background()

	// First reconcile should wait for secrets (no error, but no secrets created)
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v (should wait for external secrets)", err)
	}

	// Verify no secrets were created
	caSecret := &corev1.Secret{}
	err = client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, caSecret)
	if err == nil {
		t.Fatalf("expected CA Secret to not exist in External mode")
	}

	serverSecret := &corev1.Secret{}
	err = client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, serverSecret)
	if err == nil {
		t.Fatalf("expected server TLS Secret to not exist in External mode")
	}
}

func TestReconcileExternalModeTriggersReloadOnExistingSecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add OpenBao scheme: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-cluster",
			Namespace: "security",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				Mode:           openbaov1alpha1.TLSModeExternal,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	now := time.Now()
	caCertPEM, caKeyPEM, err := generateCA(cluster, now)
	if err != nil {
		t.Fatalf("generateCA() error = %v", err)
	}
	caCert, caKey, parsedCAPEM, err := parseCAFromSecret(&corev1.Secret{
		Data: map[string][]byte{
			caCertKey: caCertPEM,
			caKeyKey:  caKeyPEM,
		},
	})
	if err != nil {
		t.Fatalf("parseCAFromSecret() error = %v", err)
	}
	dnsSANs := clusterpkg.ComputeRequiredDNSSANs(cluster)
	serverCertPEM, serverKeyPEM, err := issueServerCertificate(cluster, caCert, caKey, now, dnsSANs)
	if err != nil {
		t.Fatalf("issueServerCertificate() error = %v", err)
	}

	// Create external secrets manually (simulating cert-manager or user-provided)
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-cluster-tls-ca",
			Namespace: "security",
		},
		Data: map[string][]byte{
			caCertKey: caCertPEM,
			caKeyKey:  caKeyPEM,
		},
	}

	serverSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-cluster-tls-server",
			Namespace: "security",
		},
		Data: map[string][]byte{
			tlsCertKey: serverCertPEM,
			tlsKeyKey:  serverKeyPEM,
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, serverSecret).Build()

	reloader := &recordingReloadSignaler{}
	manager := NewManagerWithReloader(client, scheme, reloader)

	ctx := context.Background()

	result, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error waiting for pod CA bundle: %v", err)
	}
	if result.RequeueAfter == 0 || reloader.called {
		t.Fatal("expected to wait without triggering reload until the server TLS Secret has a valid CA bundle")
	}

	if err := client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace, Name: resourceidentity.TLSServerSecretName(cluster),
	}, serverSecret); err != nil {
		t.Fatalf("failed to read server TLS Secret: %v", err)
	}
	serverSecret.Data[caCertKey] = parsedCAPEM
	if err := client.Update(ctx, serverSecret); err != nil {
		t.Fatalf("failed to update server TLS Secret: %v", err)
	}

	// Reconcile should find the secrets and trigger reload
	_, err = manager.Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// Verify reload was triggered (for hot-reload when cert-manager rotates certs)
	if !reloader.called {
		t.Fatalf("expected reload signaler to be called when external secrets exist")
	}
	if reloader.lastHash == "" {
		t.Fatalf("expected non-empty certificate hash from reload signaler")
	}

	// Verify secrets were not modified
	updatedServerSecret := &corev1.Secret{}
	err = client.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, updatedServerSecret)
	if err != nil {
		t.Fatalf("expected server Secret to still exist: %v", err)
	}

	if string(updatedServerSecret.Data[tlsCertKey]) != string(serverCertPEM) {
		t.Fatalf("expected external server Secret to not be modified by operator")
	}
}

func TestReconcile_ACMEMode_SkipsReconciliation(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	manager := NewManagerWithReloader(k8sClient, clientgoscheme.Scheme, nil)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acme-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
				Mode:    openbaov1alpha1.TLSModeACME,
				ACME: &openbaov1alpha1.ACMEConfig{
					DirectoryURL: "https://acme-v02.api.letsencrypt.org/directory",
					Domains:      []string{"example.com"},
				},
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	ctx := context.Background()

	// Reconcile should skip TLS reconciliation for ACME mode
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// Verify no CA Secret was created (ACME mode doesn't need operator-managed secrets)
	caSecret := &corev1.Secret{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, caSecret)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected CA Secret to NOT exist in ACME mode, got: %v", err)
	}

	// Verify no server Secret was created
	serverSecret := &corev1.Secret{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.TLSServerSecretName(cluster),
	}, serverSecret)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected server Secret to NOT exist in ACME mode, got: %v", err)
	}
}

func TestReconcile_ACMEMode_WithTLSDisabled(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	manager := NewManagerWithReloader(k8sClient, clientgoscheme.Scheme, nil)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acme-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: false, // TLS disabled
				Mode:    openbaov1alpha1.TLSModeACME,
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "10Gi",
			},
		},
	}

	ctx := context.Background()

	// Reconcile should skip when TLS is disabled
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// Verify no secrets were created
	caSecret := &corev1.Secret{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      caSecretName(cluster),
	}, caSecret)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected CA Secret to NOT exist when TLS is disabled, got: %v", err)
	}
}
