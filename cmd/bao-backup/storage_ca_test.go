package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/adapter/storage"
	"github.com/kubebao/openbao-operator/internal/adapter/storageenv"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	backupconfig "github.com/kubebao/openbao-operator/internal/service/backup"
)

const storageCASnapshot = "snapshot-bytes"

func TestStorageCustomCA_MountedFilesToSDKRequest(t *testing.T) {
	for _, provider := range []string{"s3-static", "s3-ambient", "gcs", "azure"} {
		for _, trust := range []string{"matching", "wrong", "absent"} {
			t.Run(provider+"/"+trust, func(t *testing.T) {
				var requests atomic.Int32
				handlerErrors := newHTTPHandlerErrors(t)
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Contains(t, r.URL.Path, "snapshot")
					if strings.HasPrefix(provider, "s3") {
						assert.Contains(t, r.Header.Get("Authorization"), "AWS4-HMAC-SHA256")
						assert.Contains(t, r.Header.Get("Authorization"), "/eu-central-1/s3/aws4_request")
					} else if provider == "azure" {
						assert.Contains(t, r.Header.Get("Authorization"), "SharedKey")
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(storageCASnapshot)))
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("ETag", `"snapshot-etag"`)
					w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
					w.Header().Set("x-ms-blob-type", "BlockBlob")
					w.Header().Set("x-goog-generation", "1")
					_, err := io.WriteString(w, storageCASnapshot)
					if err != nil {
						handlerErrors.Errorf("write snapshot response: %v", err)
					}
				})
				server, caCert := newStorageCATestServer(t, handler)
				credsPath := t.TempDir()
				if strings.HasPrefix(provider, "s3") {
					require.NoError(t, os.WriteFile(filepath.Join(credsPath, "region"), []byte("eu-central-1"), 0o600))
				}
				if trust != "absent" {
					if trust == "wrong" {
						_, caCert = newStorageCATestServer(t, http.NotFoundHandler())
					}
					require.NoError(t, os.WriteFile(filepath.Join(credsPath, "caCert"), caCert, 0o600))
				}
				configureStorageCATestEnv(t, provider, server.URL, credsPath)
				cfg, err := backupconfig.LoadExecutorConfig()
				require.NoError(t, err)
				require.False(t, cfg.InsecureSkipVerify)
				if provider == "s3-ambient" {
					require.Nil(t, cfg.StorageCredentials, "CA and region metadata must retain ambient credential discovery")
				}
				if trust == "absent" {
					require.Empty(t, cfg.StorageCACert)
				} else {
					require.Equal(t, caCert, cfg.StorageCACert)
				}
				// Restore executor configuration must retain the storage trust too.
				settings, err := resolveRestoreSettings(cfg)
				require.NoError(t, err)
				restoreCfg := buildRestoreExecutorConfig(cfg, settings)
				require.Equal(t, cfg.StorageCACert, restoreCfg.StorageCACert)
				storageCfg, err := buildStorageConfig(&restoreCfg, existingBucket)
				require.NoError(t, err)
				if strings.HasPrefix(provider, "s3") {
					require.Equal(t, "eu-central-1", storageCfg.Region)
				}
				// The loopback HTTPS fixture is isolated to this test; production
				// configuration still enables request-time endpoint validation.
				require.True(t, storageCfg.ValidateEndpointRequests)
				storageCfg.ValidateEndpointRequests = false
				if storageCfg.S3 != nil {
					require.False(t, storageCfg.S3.InsecureSkipVerify)
					require.False(t, storageCfg.S3.EnsureExists)
				} else if storageCfg.GCS != nil {
					require.False(t, storageCfg.GCS.InsecureSkipVerify)
				} else {
					require.False(t, storageCfg.Azure.InsecureSkipVerify)
					require.True(t, storageCfg.Azure.RequireHTTPS)
				}
				store, err := storage.OpenBlobStore(t.Context(), storageCfg)
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })
				requestCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				requestCtx = policy.WithRetryOptions(requestCtx, policy.RetryOptions{MaxRetries: -1})
				reader, err := store.Download(requestCtx, "snapshot")
				if trust != "matching" {
					require.Error(t, err, "untrusted endpoint certificates must be rejected")
					require.ErrorContains(t, err, "certificate")
					require.Zero(t, requests.Load(), "TLS must fail before an HTTP request reaches the server")
					return
				}
				require.NoError(t, err)
				data, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				require.Equal(t, storageCASnapshot, string(data))
				require.Positive(t, requests.Load())
			})
		}
	}
}

func TestAzureHTTPSReaderNeverUsesPlaintextOrLogsProviderDetails(t *testing.T) {
	var plaintext atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		plaintext.Add(1)
	}))
	t.Cleanup(httpServer.Close)
	for _, tc := range []string{"direct HTTP", "redirect", "untrusted CA", "denied", "invalid URL"} {
		t.Run(tc, func(t *testing.T) {
			const sensitive = "private-query-value"
			var attempts atomic.Int32
			server, ca := newStorageCATestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if tc == "redirect" {
					http.Redirect(w, r, httpServer.URL+"/blob?sig="+sensitive, http.StatusTemporaryRedirect)
					return
				}
				http.Error(w, sensitive, http.StatusForbidden)
			}))
			endpoint := server.URL
			switch tc {
			case "direct HTTP":
				endpoint = httpServer.URL
			case "invalid URL":
				endpoint += "/%zz?sig=" + sensitive
			}
			creds := t.TempDir()
			configureStorageCATestEnv(t, "azure", "https://declared.example.test", creds)
			t.Setenv(constants.EnvExecutorMode, constants.ExecutorModeRestoreAzureIdentity)
			t.Setenv(constants.EnvBackupAzureStorageAccount, "reader")
			require.NoError(t, os.Remove(filepath.Join(creds, "accountKey")))
			connection := "AccountName=reader;AccountKey=U29tZUtleQ==;BlobEndpoint=" + endpoint
			require.NoError(t, os.WriteFile(filepath.Join(creds, "connectionString"), []byte(connection), 0o600))
			id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
				StorageAccount: "reader", Container: "snapshots", ConnectionString: connection,
			})
			if tc == "direct HTTP" || tc == "invalid URL" {
				require.Error(t, err)
				require.NotContains(t, err.Error(), sensitive)
				_, err = backupconfig.LoadExecutorConfig()
				require.Error(t, err)
				require.NotContains(t, err.Error(), sensitive)
				require.NotContains(t, err.Error(), endpoint)
				require.Zero(t, plaintext.Load())
				require.Zero(t, attempts.Load())
				return
			}
			require.NoError(t, err)
			t.Setenv(constants.EnvBackupAzureIdentity, id)
			if tc != "untrusted CA" {
				require.NoError(t, os.WriteFile(filepath.Join(creds, "caCert"), ca, 0o600))
			}
			cfg, err := backupconfig.LoadExecutorConfig()
			require.NoError(t, err)
			config, err := buildStorageConfig(cfg, existingBucket)
			require.NoError(t, err)
			require.True(t, config.ValidateEndpointRequests)
			config.ValidateEndpointRequests = false // Permit the local fixture only.
			ctx := policy.WithRetryOptions(t.Context(), policy.RetryOptions{MaxRetries: -1})
			store, err := storage.OpenBlobStore(ctx, config)
			if err == nil {
				t.Cleanup(func() { _ = store.Close() })
				_, err = store.Head(ctx, "snapshot")
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), sensitive)
			require.NotContains(t, err.Error(), server.URL)
			require.NotContains(t, err.Error(), httpServer.URL)
			if tc == "denied" {
				require.ErrorContains(t, err, "HTTP 403")
			}
			if tc == "untrusted CA" {
				require.ErrorContains(t, err, "certificate verification")
			}
			require.Zero(t, plaintext.Load())
			if tc == "redirect" || tc == "denied" {
				require.Positive(t, attempts.Load())
			} else {
				require.Zero(t, attempts.Load())
			}
		})
	}
}

func TestStorageCustomCA_PreservesAzureWorkloadIdentitySelection(t *testing.T) {
	path := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(path, "caCert"), []byte("test-ca"), 0o600))
	configureStorageCATestEnv(t, "azure", "https://testaccount.blob.core.windows.net", path)
	require.NoError(t, os.Remove(filepath.Join(path, "accountKey")))
	id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
		StorageAccount: "testaccount", Container: "snapshots", AllowWorkloadIdentity: true,
	})
	require.NoError(t, err)
	t.Setenv(constants.EnvBackupAzureIdentity, id)
	cfg, err := backupconfig.LoadExecutorConfig()
	require.NoError(t, err)
	storageCfg, err := buildStorageConfig(cfg, backupDestination)
	require.NoError(t, err)
	require.True(t, storageCfg.Azure.UseManagedIdentity)
	require.Empty(t, storageCfg.Azure.AccountKey)
	require.Empty(t, storageCfg.Azure.ConnectionString)
	require.Equal(t, []byte("test-ca"), storageCfg.Azure.CACert)
	for _, env := range []string{constants.EnvRestoreBucket, constants.EnvRestoreEndpoint} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "changed")
			_, err := resolveRestoreSettings(cfg)
			require.ErrorContains(t, err, "validated storage destination")
		})
	}
}

func configureStorageCATestEnv(t *testing.T, provider, endpoint, credsPath string) {
	t.Helper()
	t.Setenv(constants.EnvClusterNamespace, "test")
	t.Setenv(constants.EnvClusterName, "test")
	t.Setenv(constants.EnvClusterReplicas, "1")
	t.Setenv(constants.EnvBackupEndpoint, endpoint)
	t.Setenv(constants.EnvBackupBucket, "snapshots")
	t.Setenv(constants.EnvBackupRegion, "us-east-1")
	t.Setenv(constants.EnvBackupUsePathStyle, "true")
	t.Setenv(constants.EnvBackupCredentialsPath, credsPath)
	t.Setenv(constants.EnvBackupInsecureSkipVerify, "false")
	t.Setenv(constants.EnvTLSCAPath, "")
	t.Setenv(constants.EnvBackupAuthMethod, constants.BackupAuthMethodToken)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("test-token"), 0o600))
	t.Setenv(constants.EnvBackupTokenPath, tokenPath)
	t.Setenv(constants.EnvJWTTokenPath, filepath.Join(credsPath, "missing-jwt"))
	for _, name := range []string{constants.EnvRestoreEndpoint, constants.EnvRestoreBucket, constants.EnvRestoreRegion,
		constants.EnvRestoreUsePathStyle, constants.EnvBackupAzureContainer, constants.EnvBackupAzureStorageAccount,
		constants.EnvBackupAzureRequireHTTPS, constants.EnvBackupAzureIdentity, constants.EnvExecutorMode,
		constants.EnvBackupGCSProject, constants.EnvBackupPartSize, constants.EnvBackupConcurrency,
		constants.EnvAWSRoleARN, constants.EnvAWSWebIdentityTokenFile,
	} {
		t.Setenv(name, "")
	}
	t.Setenv(constants.EnvRestoreKey, "snapshot")
	t.Setenv(constants.EnvRestoreUsePathStyle, "true")
	t.Setenv(constants.EnvRestoreForce, "false")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	switch provider {
	case "s3-static":
		t.Setenv(constants.EnvBackupProvider, constants.StorageProviderS3)
		require.NoError(t, os.WriteFile(filepath.Join(credsPath, "accessKeyId"), []byte("static-access-key"), 0o600))
		secretPath := filepath.Join(credsPath, "secretAccessKey")
		require.NoError(t, os.WriteFile(secretPath, []byte("static-secret-key"), 0o600))
	case "s3-ambient":
		t.Setenv(constants.EnvRestoreS3AllowSDKCredentials, "true")
		t.Setenv(constants.EnvBackupProvider, constants.StorageProviderS3)
		t.Setenv("AWS_ACCESS_KEY_ID", "ambient-access-key")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret-key")
		t.Setenv("AWS_SESSION_TOKEN", "")
	case "gcs":
		t.Setenv(constants.EnvBackupProvider, constants.StorageProviderGCS)
		// The HTTPS emulator path avoids an external token service while retaining
		// the actual Google storage client's request and certificate verification.
		t.Setenv(constants.EnvBackupEndpoint, endpoint+"/fake-gcs-server")
	case "azure":
		t.Setenv(constants.EnvBackupProvider, constants.StorageProviderAzure)
		t.Setenv(constants.EnvBackupAzureRequireHTTPS, "true")
		t.Setenv(constants.EnvBackupAzureStorageAccount, "testaccount")
		key := base64.StdEncoding.EncodeToString([]byte("test-account-key"))
		id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
			StorageAccount: "testaccount", Container: "snapshots", Endpoint: endpoint, AccountKey: key,
		})
		require.NoError(t, err)
		t.Setenv(constants.EnvExecutorMode, constants.ExecutorModeBackupAzureIdentity)
		t.Setenv(constants.EnvBackupAzureIdentity, id)
		require.NoError(t, os.WriteFile(filepath.Join(credsPath, "accountKey"), []byte(key), 0o600))
	}
}

func newStorageCATestServer(t *testing.T, handler http.Handler) (*httptest.Server, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "storage-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "storage-test"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	certificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}
