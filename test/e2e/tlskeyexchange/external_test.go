//go:build e2e

package tlskeyexchange

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/adapter/probe"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/certs"
)

func TestExternalMLDSALifecycle(t *testing.T) {
	cluster, files, classicalCA := prepareCluster(t)
	cluster.Spec.Replicas = 1
	cluster.Spec.TLS = api.TLSConfig{Enabled: true, Mode: api.TLSModeExternal}
	serverName := portopenbao.ComputeTLSServerName(cluster)
	tlsDir := filepath.Join(files, "tls")

	classicalCert, err := os.ReadFile(filepath.Join(tlsDir, "tls.crt"))
	require.NoError(t, err)
	classicalKey, err := os.ReadFile(filepath.Join(tlsDir, "tls.key"))
	require.NoError(t, err)
	pqCA, pqCert, pqKey := mlDSACertificate(t, serverName)
	overlap := append(bytes.Clone(classicalCA), pqCA...)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-tls-ca", Namespace: cluster.Namespace},
		Data:       map[string][]byte{"ca.crt": classicalCA},
	}
	serverSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-tls-server", Namespace: cluster.Namespace},
		Data:       map[string][]byte{"tls.crt": classicalCert, "tls.key": classicalKey, "ca.crt": classicalCA},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, serverSecret).Build()
	manager := certs.NewManagerWithReloader(kube, scheme, nil)
	result, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)

	network := "pq-tls-" + uuid.NewString()
	docker(t, "network", "create", network)
	t.Cleanup(func() { docker(t, "network", "rm", network) })
	server := startNode(t, cluster, files, network, 0)
	config := portopenbao.ClientConfig{BaseURL: server.address, CACert: classicalCA, TLSServerName: serverName}
	bootstrap, err := openbao.NewClient(config)
	require.NoError(t, err)
	waitForHealth(t, bootstrap, false)
	initCtx, cancelInit := context.WithTimeout(t.Context(), 30*time.Second)
	t.Attr("phase", "PUT /v1/sys/init")
	initialized, err := bootstrap.Init(initCtx, openbao.InitRequest{})
	cancelInit()
	require.NoError(t, err)
	require.NotEmpty(t, initialized.RootToken)
	t.Attr("completed", "PUT /v1/sys/init")
	t.Attr("phase", "assertions")
	config.Token = initialized.RootToken

	for _, step := range []struct {
		name             string
		trust, cert, key []byte
		obsoleteTrust    []byte
		algorithm        x509.PublicKeyAlgorithm
		checkSnapshot    bool
	}{
		{name: "stage replacement CA", trust: overlap, cert: classicalCert, key: classicalKey, algorithm: x509.ECDSA},
		{name: "reload ML-DSA leaf", trust: overlap, cert: pqCert, key: pqKey, algorithm: x509.MLDSA},
		{name: "retire old CA", trust: pqCA, cert: pqCert, key: pqKey, obsoleteTrust: classicalCA,
			algorithm: x509.MLDSA, checkSnapshot: true},
		{name: "restore CA overlap", trust: overlap, cert: pqCert, key: pqKey, algorithm: x509.MLDSA},
		{name: "roll back serving chain", trust: overlap, cert: classicalCert, key: classicalKey, algorithm: x509.ECDSA},
		{name: "retire replacement CA", trust: classicalCA, cert: classicalCert, key: classicalKey,
			obsoleteTrust: pqCA, algorithm: x509.ECDSA},
	} {
		t.Run(step.name, func(t *testing.T) {
			defer reportSubtestFailure(t)
			caSecret.Data["ca.crt"] = step.trust
			serverSecret.Data["ca.crt"] = step.trust
			serverSecret.Data["tls.crt"], serverSecret.Data["tls.key"] = step.cert, step.key
			require.NoError(t, kube.Update(t.Context(), caSecret))
			require.NoError(t, kube.Update(t.Context(), serverSecret))
			result, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			for name, data := range map[string][]byte{"ca.crt": step.trust, "tls.crt": step.cert, "tls.key": step.key} {
				require.NoError(t, os.WriteFile(filepath.Join(tlsDir, name), data, 0600))
			}
			for _, address := range []string{server.address, server.metricsAddress} {
				waitForTLSLeaf(t, address, serverName, step.trust, step.algorithm)
				if len(step.obsoleteTrust) > 0 {
					_, err := dialHybridTLS(t, address, serverName, step.obsoleteTrust)
					var unknownCA x509.UnknownAuthorityError
					require.ErrorAs(t, err, &unknownCA)
				}
			}
			config.CACert = step.trust
			active, err := openbao.NewClient(config)
			require.NoError(t, err)
			waitForHealth(t, active, true)
			prober, err := probe.NewProber(probe.ProberConfig{
				Addr: server.address, CAFile: filepath.Join(tlsDir, "ca.crt"), ServerName: serverName,
				ReadinessPath: "/v1/sys/health?standbyok=true&perfstandbyok=true",
			})
			require.NoError(t, err)
			require.NoError(t, prober.CheckReadiness(t.Context()))
			if step.checkSnapshot {
				var snapshot bytes.Buffer
				require.NoError(t, active.Snapshot(t.Context(), &snapshot))
				require.NotZero(t, snapshot.Len())
				require.NoError(t, active.Restore(t.Context(), &snapshot, portopenbao.RestoreOptions{}))
			}
		})
	}
}

func waitForTLSLeaf(t *testing.T, address, serverName string, ca []byte, algorithm x509.PublicKeyAlgorithm) {
	t.Helper()
	require.Eventually(t, func() bool {
		state, err := dialHybridTLS(t, address, serverName, ca)
		return err == nil && state.CurveID == tls.X25519MLKEM768 &&
			len(state.VerifiedChains) > 0 && state.PeerCertificates[0].PublicKeyAlgorithm == algorithm
	}, 30*time.Second, 200*time.Millisecond, "%s did not present a trusted %s leaf over hybrid TLS", address, algorithm)
}

func dialHybridTLS(t *testing.T, address, serverName string, ca []byte) (tls.ConnectionState, error) {
	t.Helper()
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: &tls.Config{
		RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}}
	raw, err := dialer.DialContext(t.Context(), "tcp", strings.TrimPrefix(address, "https://"))
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer func() { _ = raw.Close() }()
	return raw.(*tls.Conn).ConnectionState(), nil
}

func mlDSACertificate(t *testing.T, serverName string) (root, leaf, key []byte) {
	t.Helper()
	issuer, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		Subject: pkix.Name{CommonName: "External ML-DSA test CA"},
		IsCA:    true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, ca, ca, issuer.Public(), issuer)
	require.NoError(t, err)
	signer, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	server := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		DNSNames: []string{serverName}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, server, ca, signer.Public(), issuer)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(signer)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}
